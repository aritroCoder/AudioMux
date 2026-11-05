// Command audiomux is a desktop app for Sony WH-CH720N (and similar) headsets and Galaxy Buds. Its UI is
// dashboard.html, shown in a native window by the OS's own web view and talking to a tiny HTTP
// server on 127.0.0.1.
package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const appName = "audiomux"

//go:embed dashboard.html
var dashboard []byte

// The tray popup (dashboard.html?tray) asks for "show", "hide" or "quit" through here; the GUI's
// main thread drains it.
var uiActions = make(chan string, 8)

const popupW, popupH = 380, 420 // the tray popup, in CSS pixels

// popupOrigin places a popup of the given size next to anchor, the tray icon's position, keeping
// it inside the monitor's work area (the screen minus taskbars and panels).
func popupOrigin(anchor, size image.Point, work image.Rectangle) image.Point {
	const m = 12
	return image.Pt(
		max(work.Min.X+m, min(anchor.X-size.X/2, work.Max.X-size.X-m)),
		max(work.Min.Y+m, min(anchor.Y-size.Y-m, work.Max.Y-size.Y-m)),
	)
}

type pairedDevice struct {
	Address   string `json:"address"`
	Name      string `json:"name"`
	Connected *bool  `json:"connected"`
	Kind      string `json:"kind,omitempty"` // controlKind; "" = unsupported
}

// controlKind names the control protocol a paired device advertises among the service UUIDs the
// OS cached from it: "sony", "galaxy", or "" for neither. The name is no guide: users rename devices.
func controlKind(has func(uuid [16]byte) bool) string {
	switch {
	case has(serviceUUID):
		return "sony"
	case has(budsUUID):
		return "galaxy"
	}
	return ""
}

// isAudio reports whether a Bluetooth Class of Device is in the Audio/Video major class
// (headsets, speakers). An unknown class (0) is kept so a headset never silently disappears.
func isAudio(cod uint32) bool { return cod == 0 || cod>>8&0x1F == 4 }

type config struct {
	Address       string `json:"address"`
	AutoReconnect *bool  `json:"auto_reconnect"`
	Lock          string `json:"lock,omitempty"`
	Theme         string `json:"theme,omitempty"`
}

// Android supplies its private files directory; desktop apps keep their existing location.
var configDir string

func configPath() string {
	if configDir != "" {
		return filepath.Join(configDir, ".audiomux.json")
	}
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".audiomux.json")
	if _, err := os.Stat(p); err != nil { // carry settings over from the pre-rename file
		os.Rename(filepath.Join(home, ".sony-headset-dashboard.json"), p)
	}
	return p
}

func loadConfig() (c config) {
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, &c)
	}
	if checkMAC(c.Address) != nil {
		c.Address = ""
	}
	return c
}

func saveConfig(h *Headset) {
	h.mu.Lock()
	b, _ := json.Marshal(config{h.address, &h.autoReconnect, h.lock, h.theme})
	h.mu.Unlock()
	os.WriteFile(configPath(), b, 0o600)
}

func main() {
	port := flag.Int("port", 0, "port for the dashboard server (default: any free port, or 8765 with --headless)")
	address := flag.String("address", "", "headset Bluetooth address, e.g. AC:80:0A:12:34:56")
	headless := flag.Bool("headless", false, "no window: only serve the dashboard at http://127.0.0.1:PORT/")
	background := flag.Bool("background", false, "start in the tray without opening the window (used when starting at sign-in)")
	flag.Parse()

	if !*headless && !claimInstance() {
		return // the open window was brought to the front instead
	}
	if *headless && *port == 0 {
		*port = 8765
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		alert(fmt.Sprintf("%s couldn't start: %v", appName, err))
		os.Exit(1)
	}
	url := "http://" + ln.Addr().String() + "/"
	cfg := loadConfig()
	if *address != "" {
		if err := checkMAC(*address); err != nil {
			log.Fatalf("--address: %v", err)
		}
		cfg.Address = *address
	}
	hs := newHeadset(strings.ToUpper(cfg.Address), cfg.AutoReconnect == nil || *cfg.AutoReconnect)
	hs.setLock(cfg.Lock) // hand-edited bad values are dropped
	hs.setTheme(cfg.Theme)

	go func() { log.Fatal(http.Serve(ln, handler(hs))) }()
	if *headless {
		fmt.Println("Serving the dashboard at", url)
		url = ""
	}
	runApp(url, *background) // returns when the window closes
}

func handler(hs *Headset) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboard)
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		b, err := hs.snapshotJSON()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	})
	mux.HandleFunc("GET /api/paired", func(w http.ResponseWriter, r *http.Request) {
		list, err := pairedDevices()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "Couldn't list paired devices: " + err.Error()})
			return
		}
		if list == nil {
			list = []pairedDevice{}
		}
		writeJSON(w, 200, list)
	})
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"start_on_boot": startOnBoot()})
	})
	mux.HandleFunc("POST /api/command", func(w http.ResponseWriter, r *http.Request) {
		// A JSON content type forces a CORS preflight, which we never grant, so other sites
		// open in the browser can't drive the headset.
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, 415, map[string]string{"error": "expected application/json"})
			return
		}
		var a cmdArgs
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&a)
		if err == nil {
			switch a.Action {
			case "connect":
				if err = hs.connect(strings.ToUpper(a.Address)); err == nil {
					saveConfig(hs)
				}
			case "disconnect":
				hs.disconnect()
			case "auto_reconnect":
				hs.setAutoReconnect(a.On)
				saveConfig(hs)
			case "lock":
				if err = hs.setLock(a.MAC); err == nil {
					saveConfig(hs)
				}
			case "theme":
				if err = hs.setTheme(a.Theme); err == nil {
					saveConfig(hs)
				}
			case "start_on_boot":
				err = setStartOnBoot(a.On)
			case "show", "hide", "quit":
				select {
				case uiActions <- a.Action:
				default: // no window (--headless), or it's busy
				}
			default:
				err = hs.command(a)
			}
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Rejects DNS rebinding: only accept requests addressed to the loopback host itself.
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" {
			writeJSON(w, 403, map[string]string{"error": "forbidden"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if cmd.Start() != nil {
		fmt.Println("Open this address in your browser:", url)
	}
}

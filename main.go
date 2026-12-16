// Command audiomux is AudioMux, a desktop app for Sony WH-CH720N (and similar) headsets and Galaxy Buds. Its UI is
// dashboard.html, shown in a native window by the OS's own web view and talking to a tiny HTTP
// server on 127.0.0.1.
package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// appName is what people see; appID names files, processes, registry values and icons, so
// changing it would orphan existing installs.
const appName, appID = "AudioMux", "audiomux"

//go:embed dashboard.html
var dashboard []byte

//go:embed models.js
var models []byte

//go:embed assets/icon.svg
var icon []byte

// The tray popup (dashboard.html?tray) asks for "show", "hide" or "quit" through here; the GUI's
// main thread drains it.
var uiActions = make(chan string, 8)

// Native session-end callbacks can exit without unwinding main's defer (notably AppKit).
var prepareShutdown = func() {}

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
	Sync      *syncConfig    `json:"bluetooth_sync,omitempty"`
	Member    string         `json:"member_id,omitempty"`
	Broadcast *broadcastPlan `json:"broadcast,omitempty"`
	blocks
	HandsFree     *bool                 `json:"hands_free,omitempty"`
	Address       string                `json:"address"`
	Mix           mixSettings           `json:"mix"`
	Playback      string                `json:"playback_source,omitempty"`
	Wired         map[string]wiredSaved `json:"wired_headsets,omitempty"` // while plugged in or in a subgroup
	Addresses     []string              `json:"addresses"`
	AutoReconnect *bool                 `json:"auto_reconnect"`
	Theme         string                `json:"theme,omitempty"`
	ShowEQ        bool                  `json:"show_eq,omitempty"`
	UpdateChannel string                `json:"update_channel,omitempty"`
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

func (h *Headset) configSnapshot() config {
	h.mu.Lock()
	defer h.mu.Unlock()
	return config{blocks: h.blocks.normalized(), HandsFree: new(h.handsFree), Address: h.address, AutoReconnect: new(h.autoReconnect), Theme: h.theme, ShowEQ: h.showEQ}
}

func saveConfig(h *Headset) error {
	h.saveMu.Lock()
	defer h.saveMu.Unlock()
	return writeConfig(h.configSnapshot())
}

func writeConfig(c config) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	path := configPath()
	f, err := os.CreateTemp(filepath.Dir(path), ".audiomux-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return os.Rename(f.Name(), path)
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
		cfg.Address, cfg.Addresses = *address, nil
	}
	hs := desktopHeadsets(cfg)
	hs.startGroups()
	prepareShutdown = hs.shutdown
	defer hs.shutdown()
	stopping := make(chan os.Signal, 1)
	signal.Notify(stopping, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stopping
		hs.shutdown()
		os.Exit(0)
	}()

	go func() { log.Fatal(http.Serve(ln, hs.handler())) }()
	if *headless {
		fmt.Println("Serving the dashboard at", url)
		url = ""
	}
	runApp(url, *background) // returns when the window closes
}

func handler(hs *Headset) http.Handler {
	return groupFor(hs).handler()
}

func (g *headsetGroup) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Set the palette before first paint, including when the saved theme
		// differs from the OS. setTheme accepts only light, dark or system.
		hs, err := g.lookup("")
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		hs.mu.Lock()
		theme := hs.theme
		hs.mu.Unlock()
		w.Write(bytes.Replace(dashboard, []byte(`data-appearance=""`), []byte(`data-appearance="`+theme+`"`), 1))
	})
	mux.HandleFunc("GET /models.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write(models)
	})
	mux.HandleFunc("GET /icon.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Write(icon)
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		b, err := g.snapshotJSON()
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
	if g.playback.backend != nil {
		mux.HandleFunc("GET /api/playback", func(w http.ResponseWriter, r *http.Request) {
			list, err := g.playback.backend.devices()
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, list)
		})
	}
	if app, ok := g.playback.backend.(appRouting); ok {
		mux.HandleFunc("GET /api/streams", func(w http.ResponseWriter, r *http.Request) {
			routes, err := app.apps()
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, routes)
		})
	}
	mux.HandleFunc("GET /api/update", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, g.updateInfo(r.URL.Query().Has("check")))
	})
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"start_on_boot": startOnBoot(), "platform": runtime.GOOS, "arch": runtime.GOARCH})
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
			case "move_stream":
				if app, ok := g.playback.backend.(appRouting); ok {
					err = app.move(a.Code, a.Source)
				} else {
					err = errors.New("use your system app volume mixer")
				}
			case "mac_loopback":
				if runtime.GOOS == "darwin" {
					openBrowser("https://github.com/ExistentialAudio/BlackHole")
				} else {
					err = errors.New("BlackHole is Mac only")
				}
			case "audio_midi":
				if runtime.GOOS == "darwin" {
					err = exec.Command("open", "-a", "Audio MIDI Setup").Run()
				} else {
					err = errors.New("Audio MIDI Setup is Mac only")
				}
			case "windows_sound", "cable_help", "app_mixer":
				if runtime.GOOS != "windows" {
					err = errors.New("Windows playback settings are unavailable")
				} else if a.Action == "app_mixer" {
					openBrowser("ms-settings:apps-volume")
				} else if a.Action == "windows_sound" {
					openBrowser("ms-settings:sound")
				} else {
					openBrowser("https://vb-audio.com/Cable/")
				}
			case "start_on_boot":
				err = setStartOnBoot(a.On)
			case "install_update":
				err = g.installUpdate()
			case "release_notes":
				openBrowser(releaseNotesURL())
			case "show", "hide", "quit":
				select {
				case uiActions <- a.Action:
				default: // no window (--headless), or it's busy
				}
			default:
				err = g.command(a)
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

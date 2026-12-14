package main

import (
	"errors"
	"image"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	user32                = windows.NewLazySystemDLL("user32.dll")
	procMessageBox        = user32.NewProc("MessageBoxW")
	procFindWindow        = user32.NewProc("FindWindowW")
	procShowWindow        = user32.NewProc("ShowWindow")
	procSetForeground     = user32.NewProc("SetForegroundWindow")
	procGetDpiForSystem   = user32.NewProc("GetDpiForSystem")
	procGetMetrics        = user32.NewProc("GetSystemMetrics")
	procIsIconic          = user32.NewProc("IsIconic")
	procSetWindowLongPtr  = user32.NewProc("SetWindowLongPtrW")
	procCallWindowProc    = user32.NewProc("CallWindowProcW")
	procDefWindowProc     = user32.NewProc("DefWindowProcW")
	procRegisterClassEx   = user32.NewProc("RegisterClassExW")
	procCreateWindowEx    = user32.NewProc("CreateWindowExW")
	procSetWindowPos      = user32.NewProc("SetWindowPos")
	procLoadImage         = user32.NewProc("LoadImageW")
	procMonitorFromPoint  = user32.NewProc("MonitorFromPoint")
	procGetMonitorInfo    = user32.NewProc("GetMonitorInfoW")
	procRegisterWindowMsg = user32.NewProc("RegisterWindowMessageW")
	procDwmSetAttr        = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
	procShellNotifyIcon   = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")
	procGetDpiForMonitor  = windows.NewLazySystemDLL("shcore.dll").NewProc("GetDpiForMonitor")
)

const (
	wmSize, wmActivate, wmClose = 0x0005, 0x0006, 0x0010
	wmTray                      = 0x8001 // WM_APP+1, the tray icon's callback message
	swHide, swShow, swRestore   = 0, 5, 9
)

// The tray popup lives on the GUI thread; only window procedures and w.Dispatch touch these.
var (
	popupWnd, trayIconHandle, wmTaskbarCreated uintptr
	popup                                      *edge.Chromium
	popupOpen, trayOK                          bool
	popupHiddenAt                              time.Time
)

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID, Flags       uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        windows.GUID
	BalloonIcon     uintptr
}

type wndClassEx struct {
	Size, Style                        uint32
	WndProc                            uintptr
	ClsExtra, WndExtra                 int32
	Instance, Icon, Cursor, Background uintptr
	MenuName, ClassName                *uint16
	IconSm                             uintptr
}

type monitorInfo struct {
	Size    uint32
	Monitor windows.Rect
	Work    windows.Rect
	Flags   uint32
}

func runApp(url string, background bool) {
	if url == "" {
		select {}
	}
	// The manifest makes the process per-monitor DPI aware, so sizes are physical pixels.
	dpi := uint(96)
	if procGetDpiForSystem.Find() == nil {
		r, _, _ := procGetDpiForSystem.Call()
		dpi = uint(r)
	}
	sw, _, _ := procGetMetrics.Call(0) // SM_CXSCREEN
	sh, _, _ := procGetMetrics.Call(1) // SM_CYSCREEN
	dataPath := filepath.Join(os.Getenv("LOCALAPPDATA"), appName, "WebView2")
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dataPath,
		WindowOptions: webview2.WindowOptions{
			Title: appName, IconId: 1, Center: true, // icon resource #1 comes from rsrc_windows_*.syso
			Width: min(1180*dpi/96, uint(sw)*9/10), Height: min(880*dpi/96, uint(sh)*9/10),
		},
	})
	if w == nil {
		openBrowser(url)
		alert(appName + " opened in your browser because the Microsoft Edge WebView2 runtime isn't installed.\n\nClick OK to quit the app.")
		return
	}
	defer w.Destroy()
	if k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE); err == nil {
		if light, _, err := k.GetIntegerValue("AppsUseLightTheme"); err == nil && light == 0 {
			on := int32(1)
			procDwmSetAttr.Call(uintptr(w.Window()), 20, uintptr(unsafe.Pointer(&on)), 4) // DWMWA_USE_IMMERSIVE_DARK_MODE
		}
		k.Close()
	}
	w.Navigate(url)

	hwnd := uintptr(w.Window())
	if createPopup(url, dataPath) == nil {
		trayOK = notifyIcon(0) // NIM_ADD
	}
	if background && trayOK {
		procShowWindow.Call(hwnd, swHide) // go-webview2 always shows the window it creates
	}
	var orig uintptr
	orig, _, _ = procSetWindowLongPtr.Call(hwnd, ^uintptr(3) /* GWLP_WNDPROC */, windows.NewCallback(func(h, msg, wp, lp uintptr) uintptr {
		if msg == 0x0016 && wp != 0 { // WM_ENDSESSION: Windows is logging off or shutting down
			prepareShutdown()
		}
		if msg == wmClose && trayOK { // keep running in the tray; without one, closing quits as before
			procShowWindow.Call(h, swHide)
			return 0
		}
		r, _, _ := procCallWindowProc.Call(orig, h, msg, wp, lp)
		return r
	}))
	go func() {
		for a := range uiActions {
			w.Dispatch(func() {
				switch a {
				case "show":
					hidePopup()
					if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
						procShowWindow.Call(hwnd, swRestore)
					} else {
						procShowWindow.Call(hwnd, swShow) // SW_RESTORE would also un-maximize it
					}
					procSetForeground.Call(hwnd)
				case "hide":
					hidePopup()
				case "quit":
					w.Terminate()
				}
			})
		}
	}()
	w.Run()
	if trayOK {
		notifyIcon(2) // NIM_DELETE, or the icon lingers until hovered
	}
}

// createPopup makes the tray popup: a borderless, hidden window with its own WebView2 showing
// the dashboard's tray mode. It also receives the tray icon's messages.
func createPopup(url, dataPath string) error {
	name, _ := windows.UTF16PtrFromString("TaskbarCreated")
	wmTaskbarCreated, _, _ = procRegisterWindowMsg.Call(uintptr(unsafe.Pointer(name)))
	var inst windows.Handle
	windows.GetModuleHandleEx(0, nil, &inst)
	trayIconHandle, _, _ = procLoadImage.Call(uintptr(inst), 1, 1 /* IMAGE_ICON */, smallIcon(49), smallIcon(50), 0) // resource #1, SM_CXSMICON × SM_CYSMICON
	if trayIconHandle == 0 {                                                                                         // dev builds without rsrc_windows_*.syso
		trayIconHandle, _, _ = procLoadImage.Call(0, 32512 /* IDI_APPLICATION */, 1, 0, 0, 0x8040 /* LR_SHARED|LR_DEFAULTSIZE */)
	}
	class, _ := windows.UTF16PtrFromString("audiomuxTray")
	wc := wndClassEx{Style: 0x20000 /* CS_DROPSHADOW */, WndProc: windows.NewCallback(popupProc), Instance: uintptr(inst), ClassName: class}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if r, _, err := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return err
	}
	title, _ := windows.UTF16PtrFromString(appName + " tray") // distinct from the main window, which claimInstance finds by title
	popupWnd, _, _ = procCreateWindowEx.Call(0x80 /* WS_EX_TOOLWINDOW: no taskbar button */, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
		0x80000000 /* WS_POPUP */, 0, 0, popupW, popupH, 0, 0, uintptr(inst), 0)
	if popupWnd == 0 {
		return errors.New("couldn't create the tray popup")
	}
	round := int32(2) // DWMWCP_ROUND; Windows 10 ignores it
	procDwmSetAttr.Call(popupWnd, 33 /* DWMWA_WINDOW_CORNER_PREFERENCE */, uintptr(unsafe.Pointer(&round)), 4)
	popup = edge.NewChromium()
	popup.DataPath = dataPath
	if !popup.Embed(popupWnd) {
		return errors.New("couldn't start WebView2 for the tray popup")
	}
	if s, err := popup.GetSettings(); err == nil {
		s.PutAreDefaultContextMenusEnabled(false)
		s.PutAreDevToolsEnabled(false)
	}
	popup.Resize()
	popup.Navigate(url + "?tray")
	popup.Hide()
	return nil
}

func smallIcon(metric uintptr) uintptr {
	r, _, _ := procGetMetrics.Call(metric)
	return r
}

func notifyIcon(op uintptr) bool {
	nid := notifyIconData{Wnd: popupWnd, ID: 1, Flags: 0x1 | 0x2 | 0x4 | 0x80 /* MESSAGE|ICON|TIP|SHOWTIP */, CallbackMessage: wmTray, Icon: trayIconHandle, Version: 4}
	nid.Size = uint32(unsafe.Sizeof(nid))
	copy(nid.Tip[:len(nid.Tip)-1], windows.StringToUTF16(appName))
	ok, _, _ := procShellNotifyIcon.Call(op, uintptr(unsafe.Pointer(&nid)))
	if ok != 0 && op == 0 {
		procShellNotifyIcon.Call(4 /* NIM_SETVERSION: version 4 reports clicks with the icon's position */, uintptr(unsafe.Pointer(&nid)))
	}
	return ok != 0
}

func popupProc(hwnd, msg, wp, lp uintptr) uintptr {
	switch {
	case msg == wmTray:
		x, y := int(int16(wp)), int(int16(wp>>16))
		switch lp & 0xFFFF {
		case 0x400, 0x7B: // NIN_SELECT (click), WM_CONTEXTMENU (right click)
			// Clicking the icon while the popup is open first deactivates, and so hides, it.
			if !popupOpen && time.Since(popupHiddenAt) > 300*time.Millisecond {
				showPopup(x, y)
			} else {
				hidePopup()
			}
		case 0x401: // NIN_KEYSELECT, which Enter sends twice, so it only opens
			showPopup(x, y)
		}
		return 0
	case msg == wmActivate && wp&0xFFFF == 0: // WA_INACTIVE
		hidePopup()
	case msg == wmSize && popup != nil:
		popup.Resize()
	case msg == wmClose: // Alt+F4
		hidePopup()
		return 0
	case msg == wmTaskbarCreated: // Explorer restarted and lost our icon
		trayOK = notifyIcon(0)
	}
	r, _, _ := procDefWindowProc.Call(hwnd, msg, wp, lp)
	return r
}

func showPopup(x, y int) {
	mon, _, _ := procMonitorFromPoint.Call(uintptr(uint32(int32(x)))|uintptr(uint32(int32(y)))<<32, 2 /* MONITOR_DEFAULTTONEAREST */)
	mi := monitorInfo{}
	mi.Size = uint32(unsafe.Sizeof(mi))
	procGetMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&mi)))
	dpi, dpiY := uint32(96), uint32(0)
	procGetDpiForMonitor.Call(mon, 0 /* MDT_EFFECTIVE_DPI */, uintptr(unsafe.Pointer(&dpi)), uintptr(unsafe.Pointer(&dpiY)))
	size := image.Pt(popupW*int(dpi)/96, popupH*int(dpi)/96)
	p := popupOrigin(image.Pt(x, y), size, image.Rect(int(mi.Work.Left), int(mi.Work.Top), int(mi.Work.Right), int(mi.Work.Bottom)))
	popupOpen = true
	procSetWindowPos.Call(popupWnd, 0, uintptr(p.X), uintptr(p.Y), uintptr(size.X), uintptr(size.Y), 0x40 /* SWP_SHOWWINDOW */)
	procSetForeground.Call(popupWnd)
	popup.Show()
	popup.Focus()
}

func hidePopup() {
	if popupOpen {
		popupOpen, popupHiddenAt = false, time.Now()
		procShowWindow.Call(popupWnd, swHide)
		popup.Hide() // lets WebView2 throttle the hidden page
	}
}

var instanceMutex windows.Handle // held for the life of the process

// claimInstance returns false, after bringing the open window to the front, if the app is
// already running: two copies would fight over the headset's single control channel.
func claimInstance() bool {
	name, _ := windows.UTF16PtrFromString(`Local\Audiomux`)
	var err error
	if instanceMutex, err = windows.CreateMutex(nil, false, name); err != windows.ERROR_ALREADY_EXISTS {
		return true
	}
	class, _ := windows.UTF16PtrFromString("webview")
	title, _ := windows.UTF16PtrFromString(appName)
	if hwnd, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title))); hwnd != 0 {
		procShowWindow.Call(hwnd, 9) // SW_RESTORE
		procSetForeground.Call(hwnd)
	}
	return false
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func startOnBoot() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(appName)
	return err == nil
}

func setStartOnBoot(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue(appName); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(appName, `"`+exe+`" --background`)
}

func alert(text string) {
	t, _ := windows.UTF16PtrFromString(text)
	c, _ := windows.UTF16PtrFromString(appName)
	procMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x40) // MB_ICONINFORMATION
}

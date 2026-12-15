//go:build !android

package main

import (
	"errors"
	"fmt"
	"image"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

func init() { runtime.LockOSThread() } // GTK must run on the main thread

func runApp(url string, background bool) {
	if url == "" {
		select {}
	}
	if err := gtkWindow(url, background); err != nil {
		fmt.Printf("Couldn't open a window (%v); showing the dashboard in your browser instead.\n", err)
		openBrowser(url)
		select {}
	}
}

func gtkWindow(url string, background bool) error {
	const flags = purego.RTLD_NOW | purego.RTLD_GLOBAL
	gtk, err := purego.Dlopen("libgtk-3.so.0", flags)
	if err != nil {
		return errors.New("GTK 3 isn't installed")
	}
	var webkit uintptr
	for _, name := range []string{"libwebkit2gtk-4.1.so.0", "libwebkit2gtk-4.0.so.37"} {
		if webkit, err = purego.Dlopen(name, flags); err == nil {
			break
		}
	}
	if err != nil {
		return errors.New("WebKitGTK isn't installed (package libwebkit2gtk-4.1-0)")
	}
	var (
		setPrgname     func(string)
		initCheck      func(argc, argv uintptr) bool
		windowNew      func(int32) uintptr
		setTitle       func(uintptr, string)
		setIconName    func(uintptr, string)
		setDefaultSize func(uintptr, int32, int32)
		containerAdd   func(uintptr, uintptr)
		showAll        func(uintptr)
		hide           func(uintptr)
		present        func(uintptr)
		setDecorated   func(uintptr, bool)
		setSkipTaskbar func(uintptr, bool)
		setSkipPager   func(uintptr, bool)
		setKeepAbove   func(uintptr, bool)
		setResizable   func(uintptr, bool)
		move           func(uintptr, int32, int32)
		signalConnect  func(instance uintptr, signal string, handler, data, destroy uintptr, flags int32) uint64
		idleAdd        func(fn, data uintptr) uint32
		gtkMain        func()
		gtkMainQuit    func()
		displayDefault func() uintptr
		monitorAt      func(display uintptr, x, y int32) uintptr
		workarea       func(monitor uintptr, rect *[4]int32)
		webViewNew     func() uintptr
		loadURI        func(uintptr, string)
		permAllow      func(uintptr)
	)
	purego.RegisterLibFunc(&setPrgname, gtk, "g_set_prgname") // matches StartupWMClass in the .desktop file
	purego.RegisterLibFunc(&initCheck, gtk, "gtk_init_check")
	purego.RegisterLibFunc(&windowNew, gtk, "gtk_window_new")
	purego.RegisterLibFunc(&setTitle, gtk, "gtk_window_set_title")
	purego.RegisterLibFunc(&setIconName, gtk, "gtk_window_set_icon_name")
	purego.RegisterLibFunc(&setDefaultSize, gtk, "gtk_window_set_default_size")
	purego.RegisterLibFunc(&containerAdd, gtk, "gtk_container_add")
	purego.RegisterLibFunc(&showAll, gtk, "gtk_widget_show_all")
	purego.RegisterLibFunc(&hide, gtk, "gtk_widget_hide")
	purego.RegisterLibFunc(&present, gtk, "gtk_window_present")
	purego.RegisterLibFunc(&setDecorated, gtk, "gtk_window_set_decorated")
	purego.RegisterLibFunc(&setSkipTaskbar, gtk, "gtk_window_set_skip_taskbar_hint")
	purego.RegisterLibFunc(&setSkipPager, gtk, "gtk_window_set_skip_pager_hint")
	purego.RegisterLibFunc(&setKeepAbove, gtk, "gtk_window_set_keep_above")
	purego.RegisterLibFunc(&setResizable, gtk, "gtk_window_set_resizable")
	purego.RegisterLibFunc(&move, gtk, "gtk_window_move")
	purego.RegisterLibFunc(&signalConnect, gtk, "g_signal_connect_data")
	purego.RegisterLibFunc(&idleAdd, gtk, "g_idle_add")
	purego.RegisterLibFunc(&gtkMain, gtk, "gtk_main")
	purego.RegisterLibFunc(&gtkMainQuit, gtk, "gtk_main_quit")
	purego.RegisterLibFunc(&displayDefault, gtk, "gdk_display_get_default")
	purego.RegisterLibFunc(&monitorAt, gtk, "gdk_display_get_monitor_at_point")
	purego.RegisterLibFunc(&workarea, gtk, "gdk_monitor_get_workarea")
	purego.RegisterLibFunc(&webViewNew, webkit, "webkit_web_view_new")
	purego.RegisterLibFunc(&loadURI, webkit, "webkit_web_view_load_uri")
	purego.RegisterLibFunc(&permAllow, webkit, "webkit_permission_request_allow")
	quit, err := purego.Dlsym(gtk, "gtk_main_quit")
	if err != nil {
		return err
	}

	setPrgname(appID) // the WM_CLASS that audiomux.desktop's StartupWMClass matches
	if !initCheck(0, 0) {
		return errors.New("no display")
	}
	win := windowNew(0) // GTK_WINDOW_TOPLEVEL
	setTitle(win, appName)
	setIconName(win, appID)
	setDefaultSize(win, 1180, 860)
	view := webViewNew()
	containerAdd(win, view)
	signalConnect(win, "destroy", quit, 0, 0, 0)
	// WebKitGTK denies getUserMedia unless the app answers; only our own loopback page is ever
	// loaded here, and the only thing it asks for is the microphone for the "Test mic" meter.
	allow := purego.NewCallback(func(_, request, _ uintptr) int32 { permAllow(request); return 1 })
	signalConnect(view, "permission-request", allow, 0, 0, 0)
	loadURI(view, url)

	// The tray popup: an undecorated window with the dashboard's tray mode, hidden until the icon
	// is clicked. Wayland ignores move(), so there the compositor decides where it goes.
	popup := windowNew(0)
	setTitle(popup, appName)
	setDecorated(popup, false)
	setSkipTaskbar(popup, true)
	setSkipPager(popup, true)
	setKeepAbove(popup, true)
	setResizable(popup, false)
	setDefaultSize(popup, popupW, popupH)
	popupView := webViewNew()
	containerAdd(popup, popupView)
	loadURI(popupView, url+"?tray")
	var open bool
	var hiddenAt time.Time
	hidePopup := func() {
		if open {
			open, hiddenAt = false, time.Now()
			hide(popup)
		}
	}
	signalConnect(popup, "focus-out-event", purego.NewCallback(func(_, _, _ uintptr) int32 { hidePopup(); return 0 }), 0, 0, 0)
	signalConnect(popup, "delete-event", purego.NewCallback(func(_, _, _ uintptr) int32 { hidePopup(); return 1 }), 0, 0, 0)

	trayOK := statusNotifier(func(x, y int) {
		// Clicking the icon while the popup is open first takes its focus, and so hides it.
		if open || time.Since(hiddenAt) < 300*time.Millisecond {
			hidePopup()
			return
		}
		var r [4]int32 // GdkRectangle: x, y, width, height
		workarea(monitorAt(displayDefault(), int32(x), int32(y)), &r)
		p := popupOrigin(image.Pt(x, y), image.Pt(popupW, popupH), image.Rect(int(r[0]), int(r[1]), int(r[0]+r[2]), int(r[1]+r[3])))
		move(popup, int32(p.X), int32(p.Y))
		showAll(popup)
		present(popup)
		open = true
	})
	if !background || !trayOK {
		showAll(win)
	}
	// With a tray icon, closing the window keeps the app (and the headset link) running.
	signalConnect(win, "delete-event", purego.NewCallback(func(w, _, _ uintptr) int32 {
		if !trayOK {
			return 0
		}
		hide(w)
		return 1
	}), 0, 0, 0)

	onMain := make(chan string, len(uiActions))
	idle := purego.NewCallback(func(uintptr) int32 {
		switch <-onMain {
		case "show":
			hidePopup()
			showAll(win) // the web view inside is still hidden if the window never was shown
			present(win)
		case "hide":
			hidePopup()
		case "quit":
			gtkMainQuit()
		}
		return 0 // run once
	})
	go func() {
		for a := range uiActions {
			onMain <- a
			idleAdd(idle, 0)
		}
	}()
	gtkMain()
	return nil
}

// statusNotifier publishes a tray icon over D-Bus (the StatusNotifierItem spec that KDE, GNOME's
// AppIndicator extension, XFCE, Cinnamon and waybar host) and calls click for left and right
// clicks with the screen position the panel reports. It returns false when no panel is listening.
// ponytail: registers once at startup; a panel that restarts later loses the icon until the app does.
func statusNotifier(click func(x, y int)) bool {
	gio, err := purego.Dlopen("libgio-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return false
	}
	var (
		busGet         func(busType int32, cancellable, gerr uintptr) uintptr
		uniqueName     func(conn uintptr) string
		nodeInfoNew    func(xml string, gerr uintptr) uintptr
		lookupIface    func(node uintptr, name string) uintptr
		registerObject func(conn uintptr, path string, iface uintptr, vtable *[11]uintptr, data, free, gerr uintptr) uint32
		callSync       func(conn uintptr, dest, path, iface, method string, params, replyType uintptr, flags, timeout int32, cancellable, gerr uintptr) uintptr
		returnValue    func(invocation, value uintptr)
		newString      func(string) uintptr
		newBool        func(bool) uintptr
		newTuple       func(children *uintptr, n uintptr) uintptr
		childValue     func(v uintptr, i uintptr) uintptr
		getInt32       func(v uintptr) int32
		unref          func(v uintptr)
	)
	purego.RegisterLibFunc(&busGet, gio, "g_bus_get_sync")
	purego.RegisterLibFunc(&uniqueName, gio, "g_dbus_connection_get_unique_name")
	purego.RegisterLibFunc(&nodeInfoNew, gio, "g_dbus_node_info_new_for_xml")
	purego.RegisterLibFunc(&lookupIface, gio, "g_dbus_node_info_lookup_interface")
	purego.RegisterLibFunc(&registerObject, gio, "g_dbus_connection_register_object")
	purego.RegisterLibFunc(&callSync, gio, "g_dbus_connection_call_sync")
	purego.RegisterLibFunc(&returnValue, gio, "g_dbus_method_invocation_return_value")
	purego.RegisterLibFunc(&newString, gio, "g_variant_new_string")
	purego.RegisterLibFunc(&newBool, gio, "g_variant_new_boolean")
	purego.RegisterLibFunc(&newTuple, gio, "g_variant_new_tuple")
	purego.RegisterLibFunc(&childValue, gio, "g_variant_get_child_value")
	purego.RegisterLibFunc(&getInt32, gio, "g_variant_get_int32")
	purego.RegisterLibFunc(&unref, gio, "g_variant_unref")

	conn := busGet(2 /* G_BUS_TYPE_SESSION */, 0, 0)
	if conn == 0 {
		return false
	}
	const sni = "org.kde.StatusNotifierItem"
	node := nodeInfoNew(`<node><interface name="`+sni+`">
		<property name="Category" type="s" access="read"/><property name="Id" type="s" access="read"/>
		<property name="Title" type="s" access="read"/><property name="Status" type="s" access="read"/>
		<property name="IconName" type="s" access="read"/><property name="ItemIsMenu" type="b" access="read"/>
		<method name="Activate"><arg type="i" direction="in"/><arg type="i" direction="in"/></method>
		<method name="SecondaryActivate"><arg type="i" direction="in"/><arg type="i" direction="in"/></method>
		<method name="ContextMenu"><arg type="i" direction="in"/><arg type="i" direction="in"/></method>
		<method name="Scroll"><arg type="i" direction="in"/><arg type="s" direction="in"/></method>
	</interface></node>`, 0)
	props := map[string]string{"Category": "Hardware", "Id": appID, "Title": appName, "Status": "Active", "IconName": "audio-headphones"}
	sniVTable = [11]uintptr{ // GDBusInterfaceVTable: method_call, get_property, set_property, padding
		purego.NewCallback(func(_, _, _, _ uintptr, method *byte, params, invocation, _ uintptr) uintptr {
			if m := unix.BytePtrToString(method); m != "Scroll" {
				x, y := childValue(params, 0), childValue(params, 1)
				click(int(getInt32(x)), int(getInt32(y)))
				unref(x)
				unref(y)
			}
			returnValue(invocation, 0)
			return 0
		}),
		purego.NewCallback(func(_, _, _, _ uintptr, prop *byte, _, _ uintptr) uintptr {
			if p := unix.BytePtrToString(prop); p != "ItemIsMenu" {
				return newString(props[p])
			}
			return newBool(false) // clicks call Activate instead of opening a menu
		}),
	}
	if registerObject(conn, "/StatusNotifierItem", lookupIface(node, sni), &sniVTable, 0, 0, 0) == 0 {
		return false
	}
	name := newString(uniqueName(conn))
	reply := callSync(conn, "org.kde.StatusNotifierWatcher", "/StatusNotifierWatcher", "org.kde.StatusNotifierWatcher",
		"RegisterStatusNotifierItem", newTuple(&name, 1), 0, 0, 2000, 0, 0)
	if reply == 0 {
		return false
	}
	unref(reply)
	return true
}

var sniVTable [11]uintptr // GLib keeps a pointer to it for the life of the registration

var instanceLock net.Listener // held for the life of the process

// claimInstance uses an abstract-namespace socket as the lock: the kernel frees it on exit. A
// second launch connects to it, which brings the (possibly hidden) window back.
func claimInstance() bool {
	var err error
	if instanceLock, err = net.Listen("unix", "@"+appID); err != nil {
		if c, err := net.Dial("unix", "@"+appID); err == nil {
			c.Close()
		}
		fmt.Println(appName + " is already running.")
		return false
	}
	go func() {
		for {
			c, err := instanceLock.Accept()
			if err != nil {
				return
			}
			c.Close()
			select {
			case uiActions <- "show":
			default:
			}
		}
	}()
	return true
}

func alert(text string) { fmt.Println(text) }

// Starting at sign-in is an XDG autostart entry, which every desktop environment reads.
func autostartPath() string {
	dir, _ := os.UserConfigDir() // $XDG_CONFIG_HOME or ~/.config
	return filepath.Join(dir, "autostart", appID+".desktop")
}

func startOnBoot() bool {
	_, err := os.Stat(autostartPath())
	return err == nil
}

func setStartOnBoot(on bool) error {
	p := autostartPath()
	if !on {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// ponytail: quotes the path for spaces but doesn't escape " ` $ \ in it, which install paths don't contain.
	exe = strings.ReplaceAll(exe, "%", "%%")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte("[Desktop Entry]\nType=Application\nName="+appName+"\nExec=\""+exe+"\" --background\nIcon="+appID+"\nX-GNOME-Autostart-enabled=true\n"), 0o644)
}

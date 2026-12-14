package main

import (
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

type nsRect struct{ X, Y, W, H float64 }
type nsSize struct{ W, H float64 }

func runApp(url string, background bool) {
	const fw = "/System/Library/Frameworks/"
	for _, lib := range []string{"AppKit.framework/AppKit", "WebKit.framework/WebKit"} {
		if _, err := purego.Dlopen(fw+lib, purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			panic(err)
		}
	}
	app := objc.ID(objc.GetClass("NSApplication")).Send(sel("sharedApplication"))
	if url == "" { // headless still needs the run loop for IOBluetooth callbacks
		app.Send(sel("setActivationPolicy:"), 2) // NSApplicationActivationPolicyProhibited
		app.Send(sel("run"))
		return
	}
	app.Send(sel("setActivationPolicy:"), 0) // regular app: Dock icon and menu bar

	// Closing the window only hides it, so the menu bar icon (and the headset link) stay up; the
	// Dock icon or "Open audiomux" brings it back and Quit ends the app.
	var win, popover, button objc.ID
	closePopover := func() { popover.Send(sel("performClose:"), objc.ID(0)) }
	showMain := func() {
		closePopover()
		win.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
		app.Send(sel("activateIgnoringOtherApps:"), true)
	}
	var showPopover func(objc.ID, objc.SEL, nsRect, objc.ID, uint64)
	appDelegate, err := objc.RegisterClass("AudiomuxAppDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
		{Cmd: sel("applicationShouldTerminate:"), Fn: func(objc.ID, objc.SEL, objc.ID) uint64 {
			// Keep the main run loop available for IOBluetooth writes while releasing our fix.
			go func() {
				prepareShutdown()
				post(func() { app.Send(sel("replyToApplicationShouldTerminate:"), true) })
			}()
			return 2 // NSTerminateLater
		}},
		{Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return false }},
		{Cmd: sel("applicationShouldHandleReopen:hasVisibleWindows:"), Fn: func(objc.ID, objc.SEL, objc.ID, bool) bool { showMain(); return true }},
		{Cmd: sel("windowShouldClose:"), Fn: func(_ objc.ID, _ objc.SEL, w objc.ID) bool { w.Send(sel("orderOut:"), objc.ID(0)); return false }},
		{Cmd: sel("togglePopover:"), Fn: func(objc.ID, objc.SEL, objc.ID) {
			if objc.Send[bool](popover, sel("isShown")) {
				closePopover()
				return
			}
			app.Send(sel("activateIgnoringOtherApps:"), true) // or the popover's page can't take clicks and keys
			// An empty rect means the button's bounds; 1 is NSRectEdgeMinY, below the menu bar.
			showPopover(popover, sel("showRelativeToRect:ofView:preferredEdge:"), nsRect{}, button, 1)
		}},
	})
	if err != nil {
		panic(err)
	}
	delegate := objc.ID(appDelegate).Send(sel("new"))
	app.Send(sel("setDelegate:"), delegate)

	menuItem := func(title, action, key string) objc.ID {
		return objc.ID(objc.GetClass("NSMenuItem")).Send(sel("alloc")).Send(sel("initWithTitle:action:keyEquivalent:"), nsString(title), sel(action), nsString(key))
	}
	appMenu := objc.ID(objc.GetClass("NSMenu")).Send(sel("new"))
	appMenu.Send(sel("addItem:"), menuItem("Hide "+appName, "hide:", "h"))
	appMenu.Send(sel("addItem:"), menuItem("Quit "+appName, "terminate:", "q"))
	appItem := objc.ID(objc.GetClass("NSMenuItem")).Send(sel("new"))
	appItem.Send(sel("setSubmenu:"), appMenu)
	bar := objc.ID(objc.GetClass("NSMenu")).Send(sel("new"))
	bar.Send(sel("addItem:"), appItem)
	app.Send(sel("setMainMenu:"), bar)

	// Struct and float arguments need typed signatures, so these go through their own objc_msgSend bindings.
	var initWindow func(objc.ID, objc.SEL, nsRect, uint64, uint64, bool) objc.ID
	var initWebView func(objc.ID, objc.SEL, nsRect, objc.ID) objc.ID
	msgSend, err := purego.Dlsym(purego.RTLD_DEFAULT, "objc_msgSend")
	if err != nil {
		panic(err)
	}
	var setContentSize func(objc.ID, objc.SEL, nsSize)
	var statusItem func(objc.ID, objc.SEL, float64) objc.ID
	purego.RegisterFunc(&initWindow, msgSend)
	purego.RegisterFunc(&initWebView, msgSend)
	purego.RegisterFunc(&showPopover, msgSend)
	purego.RegisterFunc(&setContentSize, msgSend)
	purego.RegisterFunc(&statusItem, msgSend)

	frame := nsRect{0, 0, 1180, 860}
	const titled, closable, miniaturizable, resizable = 1 << 0, 1 << 1, 1 << 2, 1 << 3
	win = initWindow(objc.ID(objc.GetClass("NSWindow")).Send(sel("alloc")), sel("initWithContentRect:styleMask:backing:defer:"),
		frame, titled|closable|miniaturizable|resizable, 2 /* NSBackingStoreBuffered */, false)
	win.Send(sel("setTitle:"), nsString(appName))
	win.Send(sel("center"))
	win.Send(sel("setFrameAutosaveName:"), nsString("main")) // restores the last size and position
	win.Send(sel("setDelegate:"), delegate)
	webView := func(frame nsRect, url string) objc.ID {
		v := initWebView(objc.ID(objc.GetClass("WKWebView")).Send(sel("alloc")), sel("initWithFrame:configuration:"),
			frame, objc.ID(objc.GetClass("WKWebViewConfiguration")).Send(sel("new")))
		nsURL := objc.ID(objc.GetClass("NSURL")).Send(sel("URLWithString:"), nsString(url))
		v.Send(sel("loadRequest:"), objc.ID(objc.GetClass("NSURLRequest")).Send(sel("requestWithURL:"), nsURL))
		return v
	}
	win.Send(sel("setContentView:"), webView(frame, url))

	// Menu bar icon and its popover, which shows the dashboard's tray mode.
	vc := objc.ID(objc.GetClass("NSViewController")).Send(sel("new"))
	vc.Send(sel("setView:"), webView(nsRect{0, 0, popupW, popupH}, url+"?tray"))
	popover = objc.ID(objc.GetClass("NSPopover")).Send(sel("new"))
	popover.Send(sel("setContentViewController:"), vc)
	setContentSize(popover, sel("setContentSize:"), nsSize{popupW, popupH})
	popover.Send(sel("setBehavior:"), 1) // NSPopoverBehaviorTransient: closes on any click outside
	item := statusItem(objc.ID(objc.GetClass("NSStatusBar")).Send(sel("systemStatusBar")), sel("statusItemWithLength:"), -1 /* NSVariableStatusItemLength */)
	item.Send(sel("retain")) // the status bar doesn't keep it; released, the icon vanishes
	button = item.Send(sel("button"))
	button.Send(sel("setImage:"), objc.ID(objc.GetClass("NSImage")).Send(sel("imageWithSystemSymbolName:accessibilityDescription:"), nsString("headphones"), nsString(appName)))
	button.Send(sel("setTarget:"), delegate)
	button.Send(sel("setAction:"), sel("togglePopover:"))

	go func() {
		for a := range uiActions {
			post(func() {
				switch a {
				case "show":
					showMain()
				case "hide":
					closePopover()
				case "quit":
					app.Send(sel("terminate:"), objc.ID(0))
				}
			})
		}
	}()
	if !background {
		win.Send(sel("makeKeyAndOrderFront:"), objc.ID(0))
		app.Send(sel("activateIgnoringOtherApps:"), true)
	}
	app.Send(sel("run"))
}

// macOS itself keeps a .app single-instance.
func claimInstance() bool { return true }

func alert(text string) { fmt.Println(text) }

// Starting at sign-in is a per-user LaunchAgent; launchd runs it at the next login.
func launchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "dev.audiomux.login.plist")
}

func startOnBoot() bool {
	_, err := os.Stat(launchAgentPath())
	return err == nil
}

func setStartOnBoot(on bool) error {
	p := launchAgentPath()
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
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>dev.audiomux.login</string>
  <key>ProgramArguments</key><array><string>`+html.EscapeString(exe)+`</string><string>--background</string></array>
  <key>RunAtLoad</key><true/>
</dict></plist>
`), 0o644)
}

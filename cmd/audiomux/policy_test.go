package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"audiomux/web"
)

func TestLockPreservesMultipointAndRecoversPlayback(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 1), disconnectLaptop: true, managePlayback: true}
	h, _ := lockSession(t, f)
	if err := h.setLock(phone); err != nil {
		t.Fatal(err)
	}
	dis, _ := deviceAction(0, "disconnect", laptop)
	if f.didSend(dis.payload) || !state(h).Devices[1].Connected || !nativeSwitch(h, false) {
		t.Fatal("lock must fix playback while keeping the idle laptop connected")
	}
	for _, a := range []cmdArgs{
		{Action: "play_here", MAC: laptop},
		{Action: "device", Op: "disconnect", MAC: phone},
		{Action: "device", Op: "unpair", MAC: phone},
	} {
		if h.command(a) == nil {
			t.Fatalf("accepted conflicting command %+v", a)
		}
	}
	if h.blockSource(h.address, phone, true) == nil {
		t.Fatal("blocked the lock target")
	}

	// A peer can leave and return while playback is locked.
	f.push(kindCmd2, deviceList(0x39, 0, 1))
	waitUntil(t, func() bool { return !state(h).Devices[1].Connected })
	if err := h.command(cmdArgs{Action: "pairing_mode", On: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.command(cmdArgs{Action: "device", Op: "connect", MAC: laptop}); err != nil {
		t.Fatal(err)
	}
	f.push(kindCmd2, deviceList(0x39, 2, 2))
	back, _ := switchPlayback(phone)
	waitUntil(t, func() bool {
		return f.didSend(back.payload) && state(h).Devices[0].Playing && nativeSwitch(h, false)
	})
	forget, _ := deviceAction(0, "unpair", laptop)
	if lockedMAC(h) != phone || !state(h).Devices[1].Connected || f.didSend(dis.payload) || f.didSend(forget.payload) {
		t.Fatal("playback recovery changed multipoint connections or pairing")
	}

	// Blocking the same peer explicitly must still disconnect it.
	if err := h.blockSource(h.address, laptop, true); err != nil {
		t.Fatal(err)
	}
	if !f.didSend(dis.payload) || state(h).Devices[1].Connected || lockedMAC(h) != phone {
		t.Fatal("explicit block failed during playback lock")
	}
	if err := h.setLock(""); err != nil {
		t.Fatal(err)
	}
	if h.command(cmdArgs{Action: "device", Op: "connect", MAC: laptop}) == nil {
		t.Fatal("unlock bypassed explicit block")
	}
}

func TestBlockSourceReadbackRetryAndUnblock(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = phone
	h.mu.Unlock()
	if h.blockSource(h.address, phone, true) == nil || h.blockSource(phone, laptop, true) == nil || h.blockSource(h.address, "invalid", true) == nil {
		t.Fatal("accepted controller, stale headset or malformed block")
	}
	if err := h.blockSource(h.address, strings.ToLower(laptop), true); err != nil {
		t.Fatal(err)
	}
	dis, _ := deviceAction(0, "disconnect", laptop)
	if !f.didSend(dis.payload) || !state(h).Devices[1].Connected {
		t.Fatal("must send disconnect immediately without assuming ACK means disconnected")
	}
	for _, action := range []string{"device", "play_here"} {
		if h.command(cmdArgs{Action: action, Op: "connect", MAC: strings.ToLower(laptop)}) == nil {
			t.Fatalf("blocked peer accepted %s", action)
		}
	}
	f.mu.Lock()
	f.disconnectLaptop = true
	f.mu.Unlock()
	waitUntil(t, func() bool { return !state(h).Devices[1].Connected })
	// A silent automatic reconnect must also be detected without a playback lock.
	f.mu.Lock()
	f.deviceReply = deviceList(0x37, 2, 1)
	f.mu.Unlock()
	waitUntil(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return bytes.Equal(f.deviceReply, deviceList(0x37, 0, 1))
	})
	if err := h.blockSource(h.address, laptop, false); err != nil {
		t.Fatal(err)
	}
	if err := h.command(cmdArgs{Action: "device", Op: "connect", MAC: laptop}); err != nil {
		t.Fatal(err)
	}
}

func TestSavedBlocksApplyBeforeDialAndStayScoped(t *testing.T) {
	old := configDir
	configDir = t.TempDir()
	t.Cleanup(func() { configDir = old })
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 0, 1)}
	h, _ := lockSession(t, f)
	srv := handler(h)
	post := func(a cmdArgs) {
		t.Helper()
		body, _ := json.Marshal(a)
		r := httptest.NewRequest("POST", "http://localhost/api/command", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	post(cmdArgs{Action: "block_source", Address: h.address, MAC: laptop, On: true})
	post(cmdArgs{Action: "block_headset", Address: strings.ToLower(h.address), On: true})
	if h.current() != nil {
		t.Fatal("blocked headset still connected")
	}
	post(cmdArgs{Action: "theme", Theme: "dark"})
	restarted := configuredHeadset(loadConfig())
	defer restarted.disconnect()
	if restarted.connect(h.address) == nil {
		t.Fatal("manual connect bypassed block")
	}
	restarted.mu.Lock()
	enabled := restarted.enabled
	restarted.mu.Unlock()
	if enabled {
		t.Fatal("blocked headset enabled at startup")
	}
	var s struct {
		Headsets []string `json:"blocked_headsets"`
		Sources  []string `json:"blocked_sources"`
	}
	b, _ := restarted.snapshotJSON()
	if err := json.Unmarshal(b, &s); err != nil || !slices.Equal(s.Headsets, []string{h.address}) || !slices.Equal(s.Sources, []string{laptop}) {
		t.Fatalf("lost blocks after restart: %s", b)
	}
	if err := restarted.blockSource(h.address, laptop, false); err != nil {
		t.Fatalf("offline unblock: %v", err)
	}
	if err := restarted.blockHeadset(h.address, false); err != nil {
		t.Fatal(err)
	}
	restarted.mu.Lock()
	defer restarted.mu.Unlock()
	if restarted.sourceBlocked(laptop) {
		t.Fatal("offline unblock did not clear the saved rule")
	}
	restarted.blocks.setSource(h.address, laptop, true)
	restarted.address = phone
	if restarted.enabled || restarted.sourceBlocked(laptop) || len(restarted.blocks.Headsets) != 0 {
		t.Fatal("unblock connected automatically or a source block leaked across headsets")
	}
}

func TestBlockWhileDialing(t *testing.T) {
	old := openLink
	t.Cleanup(func() { openLink = old })
	dialing, release := make(chan struct{}), make(chan struct{})
	f := &fakeHeadset{inbox: make(chan []byte, 16)}
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) { close(dialing); <-release; return f, nil }
	h := newHeadset(phone, true)
	<-dialing
	if err := h.blockHeadset(phone, true); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitUntil(t, func() bool { return len(f.inbox) == 1 && state(h).Status == "disconnected" })
	h.setAutoReconnect(true)
	time.Sleep(30 * time.Millisecond)
	if h.current() != nil || f.didSend(msgInit.payload) {
		t.Fatal("installed blocked control link")
	}
}

func TestIdleSoloLockKeepsNativeFix(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 0, 1)}
	h, _ := lockSession(t, f)
	if err := h.setLock(phone); err != nil {
		t.Fatal(err)
	}
	f.push(kindCmd2, deviceList(0x39, 0, 0))
	waitUntil(t, func() bool { return !state(h).Devices[0].Playing })
	h.reconcile()
	if f.didSend(setAutoSwitch(true).payload) || !nativeSwitch(h, false) || lockedMAC(h) != phone {
		t.Fatal("paused playback opened the lock while the target was still connected")
	}
}

func TestRemoteLockPreservesControlChannel(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = laptop
	h.mu.Unlock()
	if err := h.setLock(phone); err != nil {
		t.Fatal(err)
	}
	dis, _ := deviceAction(0, "disconnect", laptop)
	if f.didSend(dis.payload) || !nativeSwitch(h, false) {
		t.Fatal("remote lock dropped the controller or skipped native playback protection")
	}
}

func TestPreviewCoversSupportedBuds(t *testing.T) {
	for _, model := range budsModels {
		if !bytes.Contains(web.Dashboard, []byte("<option>"+model.name+"</option>")) {
			t.Errorf("missing preview for %s", model.name)
		}
	}
	w := httptest.NewRecorder()
	handler(&Headset{}).ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/models.js", nil))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), web.Models) || len(web.Models) == 0 {
		t.Fatal("3D models were not embedded in the dashboard server")
	}
}

func TestSavedBlockEnforcedOnFirstDeviceList(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1), disconnectLaptop: true}
	oldOpen, oldHost := openLink, hostAddress
	t.Cleanup(func() { openLink, hostAddress = oldOpen, oldHost })
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) { return f, nil }
	hostAddress = func() string { return phone }
	h := configuredHeadset(config{Address: addr, AutoReconnect: new(false), blocks: blocks{
		Sources: map[string][]string{strings.ToLower(addr): {strings.ToLower(laptop)}},
	}})
	defer h.disconnect()
	waitUntil(t, func() bool {
		s := state(h)
		return s.Status == "connected" && len(s.Devices) == 2 && !s.Devices[1].Connected
	})
	if !nativeSwitch(h, true) || lockedMAC(h) != "" {
		t.Fatal("restoring a block also changed playback settings")
	}
}

func TestInitialDashboardTheme(t *testing.T) {
	h := &Headset{}
	srv := handler(h)
	for _, theme := range []string{"dark", "light", ""} {
		if err := h.setTheme(theme); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/", "/?tray"} {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest("GET", "http://localhost"+path, nil))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `<html lang="en" data-appearance="`+theme+`">`) {
				t.Fatalf("initial theme %q missing from %s", theme, path)
			}
		}
	}
}

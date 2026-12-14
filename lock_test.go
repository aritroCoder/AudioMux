package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run a real session against a fake without the process-wide dial hooks or reconnect loop.
func lockSession(t *testing.T, f *fakeHeadset) (*Headset, <-chan struct{}) {
	t.Helper()
	h := &Headset{address: "AA:BB:CC:DD:EE:FF", enabled: true, link: f,
		state: State{Status: "connecting"}, ack: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		h.session(f, false)
		close(done)
	}()
	t.Cleanup(func() {
		h.disconnect()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("session did not close")
		}
	})
	waitUntil(t, func() bool { return state(h).Status == "connected" })
	return h, done
}

func lockedMAC(h *Headset) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lock
}

func nativeSwitch(h *Headset, on bool) bool {
	s := state(h)
	return s.AutoSwitch != nil && *s.AutoSwitch == on
}

func TestLockRecoversAfterIdleAndRejectedSwitch(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 2), managePlayback: true, switchFailures: 1}
	h, _ := lockSession(t, f)
	if err := h.setLock(strings.ToLower(laptop)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return nativeSwitch(h, false) })
	if lockedMAC(h) != laptop {
		t.Fatal("lock address was not normalized")
	}

	// Idle used to leave the native fix stuck off and lose the transition needed for recovery.
	f.mu.Lock()
	f.deviceReply = deviceList(0x37, 2, 0)
	f.pushLocked(kindCmd2, deviceList(0x39, 2, 0))
	f.mu.Unlock()
	waitUntil(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.switchFailures == 0
	})
	if !nativeSwitch(h, true) {
		t.Fatal("idle recovery did not release the native fix before switching")
	}

	// The target begins streaming later. Another device holds playback, with no notification.
	// Only the actual periodic poll and a retry can recover it.
	f.mu.Lock()
	f.deviceReply = deviceList(0x37, 2, 1)
	f.mu.Unlock()
	waitUntil(t, func() bool {
		s := state(h)
		return len(s.Devices) == 2 && s.Devices[1].Playing && nativeSwitch(h, false)
	})
	if lockedMAC(h) != laptop {
		t.Fatal("idle lost the session lock")
	}
	f.mu.Lock()
	switches := 0
	back, _ := switchPlayback(laptop)
	for _, p := range f.sent {
		if bytes.Equal(p, back.payload) {
			switches++
		}
	}
	f.mu.Unlock()
	if switches != 2 {
		t.Fatalf("got %d switch attempts, want one rejection and one recovery", switches)
	}
}

func TestLockChecksNativeSettingWithoutNotification(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 2)}
	h, _ := lockSession(t, f)
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.autoSwitch = 1 // headset changed its setting silently while idle
	start := len(f.sent)
	f.mu.Unlock()
	waitUntil(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.ContainsFunc(f.sent[start:], func(p []byte) bool {
			return bytes.Equal(p, setAutoSwitch(false).payload)
		})
	})
	waitUntil(t, func() bool { return nativeSwitch(h, false) })
}

func TestLockExpiresWithTargetAndControlConnection(t *testing.T) {
	for _, reason := range []string{"target disconnect", "control disconnect", "app disconnect"} {
		t.Run(reason, func(t *testing.T) {
			f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
				deviceReply: deviceList(0x37, 2, 2)}
			h, done := lockSession(t, f)
			if err := h.setLock(laptop); err != nil {
				t.Fatal(err)
			}
			switch reason {
			case "target disconnect":
				f.mu.Lock()
				f.deviceReply = deviceList(0x37, 0, 1)
				f.pushLocked(kindCmd2, deviceList(0x39, 0, 1))
				f.mu.Unlock()
				waitUntil(t, func() bool { return lockedMAC(h) == "" && nativeSwitch(h, true) })
			case "control disconnect":
				f.Close()
				<-done
				if s := state(h); s.Devices != nil || s.AutoSwitch != nil {
					t.Fatal("disconnected control link still reports live device state")
				}
			case "app disconnect":
				h.disconnect()
				f.mu.Lock()
				on := f.autoSwitch
				f.mu.Unlock()
				if on != 1 {
					t.Fatal("disconnect left the app's native fix enabled")
				}
			}
			if lockedMAC(h) != "" {
				t.Fatal("lock survived disconnection")
			}
		})
	}
}

func TestLockRequiresLivePlayback(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 1)}
	h, _ := lockSession(t, f)
	for _, mac := range []string{laptop, "AA:BB:CC:DD:EE:03", "invalid"} {
		if err := h.setLock(mac); err == nil {
			t.Fatalf("locked a device that is not playing: %s", mac)
		}
	}
	f.mu.Lock()
	f.deviceReply = deviceList(0x37, 2, 2) // cached state still says the phone is playing
	f.mu.Unlock()
	if err := h.setLock(phone); err == nil {
		t.Fatal("accepted a lock using stale cached playback")
	}
	h.disconnect()
	if err := h.setLock(phone); err == nil {
		t.Fatal("accepted lock after control disconnection")
	}
}

func TestDisconnectRetriesRejectedNativeRestore(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 2), restoreFails: 2}
	h, done := lockSession(t, f)
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.deviceReply = deviceList(0x37, 2, 0)
	f.pushLocked(kindCmd2, deviceList(0x39, 2, 0))
	f.mu.Unlock()
	waitUntil(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.restoreFails == 1
	})
	// Read back the rejection before disconnecting, still inside the normal retry interval.
	h.fixMu.Lock()
	h.fixMu.Unlock()
	if !nativeSwitch(h, false) {
		t.Fatal("fake did not reject the idle restore")
	}
	h.disconnect()
	<-done
	f.mu.Lock()
	on, failures := f.autoSwitch, f.restoreFails
	f.mu.Unlock()
	if on != 1 || failures != 0 {
		t.Fatalf("disconnect left native fix active: auto-switch=%d, remaining rejections=%d", on, failures)
	}
	if lockedMAC(h) != "" || h.current() != nil {
		t.Fatal("disconnect retained the session lock or link")
	}
}

func TestReconnectReleasesOwnNativeFixWithoutRestoringLock(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 2)}
	h, done := lockSession(t, f)
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	f.Close()
	<-done
	if lockedMAC(h) != "" {
		t.Fatal("control loss retained the lock")
	}

	// Reconnect to the same headset, now used by the other PC. Restore only our native setting;
	// do not switch its playback or bring back the old target lock.
	next := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 0,
		deviceReply: deviceList(0x37, 2, 1)}
	h.mu.Lock()
	h.link, h.seq, h.state = next, 0, State{Status: "connecting"}
	h.mu.Unlock()
	nextDone := make(chan struct{})
	go func() {
		h.session(next, false)
		close(nextDone)
	}()
	t.Cleanup(func() { h.disconnect(); <-nextDone })
	waitUntil(t, func() bool { return state(h).Status == "connected" && nativeSwitch(h, true) })
	back, _ := switchPlayback(laptop)
	if lockedMAC(h) != "" || next.didSend(back.payload) || !state(h).Devices[0].Playing {
		t.Fatal("reconnect reclaimed playback from the other computer")
	}
}

func TestPlaybackPollRequiresStateReply(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1,
		deviceReply: deviceList(0x37, 2, 2)}
	h, done := lockSession(t, f)
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.suppressState = true // ACKs still arrive; playback state no longer does
	f.mu.Unlock()
	if h.queryState(f, getDevices(0), true) {
		t.Fatal("accepted ACK as a fresh device list")
	}
	<-done
	if lockedMAC(h) != "" || state(h).Devices != nil {
		t.Fatal("silent session still claims a live lock")
	}
}

func TestOldLockIgnoredAndNeverSaved(t *testing.T) {
	oldDir := configDir
	configDir = t.TempDir()
	t.Cleanup(func() { configDir = oldDir })
	p := filepath.Join(configDir, ".audiomux.json")
	if err := os.WriteFile(p, []byte(`{"address":"AA:BB:CC:DD:EE:FF","lock":"`+laptop+`","theme":"dark","auto_reconnect":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := loadConfig()
	if c.Address == "" || c.Theme != "dark" || c.AutoReconnect == nil || !*c.AutoReconnect {
		t.Fatalf("lost normal settings: %+v", c)
	}
	h := &Headset{address: c.Address, lock: laptop, autoReconnect: true, theme: c.Theme}
	saveConfig(h)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["lock"]; ok {
		t.Fatal("saved a lock that would survive reboot")
	}
}

func TestOldSessionCannotSendRecoveryToNewLink(t *testing.T) {
	old := &fakeHeadset{inbox: make(chan []byte, 16)}
	current := &fakeHeadset{inbox: make(chan []byte, 16)}
	h := &Headset{link: current, ack: make(chan struct{}, 1)}
	var oldLink io.ReadWriteCloser = old
	if h.requestOn(oldLink, msgBattery, 1) {
		t.Fatal("old session request accepted")
	}
	h.handle(oldLink, packet{kind: kindCmd2, payload: deviceList(0x39, 2, 2)})
	if len(current.sent) != 0 || len(old.sent) != 0 || state(h).Devices != nil {
		t.Fatal("old session affected the new connection")
	}
}

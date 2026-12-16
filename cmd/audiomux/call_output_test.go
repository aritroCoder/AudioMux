package main

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

func outputState(h *Headset) callOutput {
	var s struct {
		Calls callOutput `json:"call_output"`
	}
	b, _ := h.snapshotJSON()
	json.Unmarshal(b, &s)
	return s.Calls
}

func TestCallOutputFollowsOnlyLocalLock(t *testing.T) {
	old := runCallOutput
	t.Cleanup(func() { runCallOutput = old })
	released := make(chan struct{}, 1)
	runCallOutput = func(address string, stop <-chan struct{}, started func()) error {
		started()
		<-stop
		released <- struct{}{}
		return errors.New("late failure")
	}
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = laptop
	h.mu.Unlock()
	if err := h.setHandsFree(true); err != nil {
		t.Fatal(err)
	}
	if err := h.setLock(phone); err != nil {
		t.Fatal(err)
	}
	if outputState(h).Status != "" {
		t.Fatal("remote lock activated this PC")
	}
	if err := h.setLock(""); err != nil {
		t.Fatal(err)
	}
	f.push(kindCmd2, deviceList(0x39, 2, 2))
	waitUntil(t, func() bool { return state(h).Devices[1].Playing })
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return outputState(h).Status == "active" })
	f.push(kindCmd2, deviceList(0x39, 0, 1))
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("stream survived lock loss")
	}
	if outputState(h).Status != "" {
		t.Fatal("stale stream callback published state")
	}
}

func TestCallOutputToggleAndStereoDuringLock(t *testing.T) {
	old := runCallOutput
	t.Cleanup(func() { runCallOutput = old })
	released := make(chan struct{})
	runCallOutput = func(address string, stop <-chan struct{}, started func()) error {
		started()
		<-stop
		close(released)
		return nil
	}
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 2)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = laptop
	h.mu.Unlock()
	if err := h.setLock(laptop); err != nil {
		t.Fatal(err)
	}
	if c := outputState(h); c.Enabled || c.Status != "" {
		t.Fatalf("activated while disabled: %+v", c)
	}
	if err := h.setHandsFree(true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return outputState(h).Status == "active" })
	if err := h.setHandsFree(false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("stereo action did not release stream")
	}
	if c := outputState(h); c.Enabled || c.Status != "" || lockedMAC(h) != laptop || !nativeSwitch(h, false) {
		t.Fatalf("stereo action changed media lock: %+v", c)
	}
	runCallOutput = func(string, <-chan struct{}, func()) error { return errors.New("endpoint unavailable") }
	if err := h.setHandsFree(true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return outputState(h).Status == "failed" })
	if outputState(h).Error != "endpoint unavailable" || lockedMAC(h) != laptop {
		t.Fatal("failed stream should report error and preserve media lock")
	}
}

func TestHandsFreeDefaultAndSavedPreference(t *testing.T) {
	oldDir, oldRun := configDir, runCallOutput
	configDir = t.TempDir()
	t.Cleanup(func() { configDir, runCallOutput = oldDir, oldRun })
	runCallOutput = func(string, <-chan struct{}, func()) error {
		t.Error("loading a preference should not open an audio stream")
		return nil
	}

	check := func(want bool) *Headset {
		t.Helper()
		h := configuredHeadset(loadConfig())
		t.Cleanup(h.disconnect)
		if c := outputState(h); c.Enabled != want || c.Status != "" {
			t.Fatalf("expected enabled=%v and idle, got %+v", want, c)
		}
		return h
	}
	check(true) // new installation
	if err := os.WriteFile(configPath(), []byte(`{"theme":"dark"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := check(true) // prior version with no preference
	for _, enabled := range []bool{false, true} {
		if err := h.setHandsFree(enabled); err != nil {
			t.Fatal(err)
		}
		if err := saveConfig(h); err != nil {
			t.Fatal(err)
		}
		h = check(enabled)
	}
}

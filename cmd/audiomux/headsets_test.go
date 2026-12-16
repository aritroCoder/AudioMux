//go:build !android

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	deskSony = "10:20:30:40:50:6A"
	deskBuds = "10:20:30:40:50:6B"
)

func desktopFakes(t *testing.T) (*fakeHeadset, *fakeBuds) {
	t.Helper()
	oldDir, oldOpen, oldPlayback := configDir, openLink, systemPlayback
	configDir, systemPlayback = t.TempDir(), &testMix{}
	t.Cleanup(func() { configDir, openLink, systemPlayback = oldDir, oldOpen, oldPlayback })
	sony := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1)}
	buds := &fakeBuds{fakeHeadset: fakeHeadset{inbox: make(chan []byte, 256)}, sku: "SM-R410NZKAINU"}
	var openedSony, openedBuds atomic.Bool
	openLink = func(address string, uuid [16]byte) (io.ReadWriteCloser, error) {
		switch {
		case address == deskSony && uuid == serviceUUID:
			if openedSony.Swap(true) {
				t.Error("duplicate Sony dial")
				break
			}
			return sony, nil
		case address == deskBuds && uuid == budsUUID:
			if openedBuds.Swap(true) {
				t.Error("duplicate Buds dial")
				break
			}
			buds.inbox <- budsFrame(budsExtStatus, unhex("000a64640101136100003f22000042014201000004660000001000010001110201000001010100009d0e0100010000000000000000000001"))
			buds.inbox <- budsFrame(budsFW, unhex("1010523431305858553041594932000000000000000052343130585855304159493200000000000000000101"))
			return buds, nil
		}
		return nil, errors.New("service unavailable")
	}
	return sony, buds
}

func TestDesktopConcurrentHeadsets(t *testing.T) {
	sony, buds := desktopFakes(t)
	g := desktopHeadsets(config{AutoReconnect: new(false), HandsFree: new(false)})
	defer g.shutdown()
	handler := g.handler()
	post := func(a cmdArgs) {
		t.Helper()
		body, _ := json.Marshal(a)
		req := httptest.NewRequest("POST", "http://localhost/api/command", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("%+v: %s", a, response.Body)
		}
	}
	post(cmdArgs{Action: "connect", Address: strings.ToLower(deskSony)})
	a, _ := g.lookup(deskSony)
	waitUntil(t, func() bool { return state(a).Status == "connected" })
	post(cmdArgs{Action: "lock", Address: deskSony, MAC: phone})
	waitUntil(t, func() bool { return nativeSwitch(a, false) })
	post(cmdArgs{Action: "connect", Address: deskBuds})
	b, _ := g.lookup(deskBuds)
	waitUntil(t, func() bool { return state(b).Status == "connected" })
	post(cmdArgs{Action: "connect", Address: deskBuds})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest("GET", "http://localhost/api/state", nil))
	type snapshot struct {
		State
		Address, Lock string
	}
	var s struct {
		snapshot
		Other map[string]snapshot `json:"other_headsets"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	first := s.Other[deskSony]
	if s.Address != deskBuds || s.Kind != "galaxy" || s.Status != "connected" || s.Lock != "" || first.Kind != "sony" || first.Status != "connected" || first.Lock != phone {
		t.Fatalf("unexpected combined state %s", response.Body)
	}
	post(cmdArgs{Action: "noise", Address: deskSony, Mode: "ambient", Level: 12, Voice: true})
	post(cmdArgs{Action: "noise", Address: deskBuds, Mode: "ambient", Level: 1})
	if !sony.didSend(unhex("68170101010 10c")) || !buds.didSend([]byte{budsNoiseControls, 2}) {
		t.Fatal("commands failed to reach their respective headsets")
	}
	if err := g.command(cmdArgs{Action: "disconnect", Address: laptop}); err == nil {
		t.Fatal("unknown target silently selected another headset")
	}
	post(cmdArgs{Action: "connect", Address: deskSony})
	if lockedMAC(a) != phone || b.current() != buds {
		t.Fatal("reselecting a headset lost the lock or the second link")
	}
	post(cmdArgs{Action: "block_headset", Address: deskBuds, On: true})
	if a.current() != sony || lockedMAC(a) != phone || b.current() != nil {
		t.Fatal("blocking Buds disturbed the Sony session or left Buds connected")
	}
	if err := g.command(cmdArgs{Action: "connect", Address: deskBuds}); err == nil {
		t.Fatal("connected blocked headset")
	}
	if !slices.Equal(loadConfig().Addresses, []string{deskSony}) {
		t.Fatal("blocked headset still scheduled for startup")
	}
	post(cmdArgs{Action: "disconnect", Address: deskSony})
	if c := loadConfig(); c.Addresses == nil || len(c.Addresses) != 0 || !sony.didSend(setAutoSwitch(true).payload) {
		t.Fatal("disconnect did not clear startup list and release lock")
	}
	restarted := desktopHeadsets(loadConfig())
	defer restarted.shutdown()
	if len(restarted.cfg.Addresses) > 0 {
		t.Fatal("explicit disconnect treated as legacy config")
	}
}

func TestDesktopRestoreConnections(t *testing.T) {
	desktopFakes(t)
	g := desktopHeadsets(config{Address: deskSony, Addresses: []string{deskSony, deskBuds, strings.ToLower(deskSony), "bad"}, AutoReconnect: new(false), HandsFree: new(false)})
	defer g.shutdown()
	a, _ := g.lookup(deskSony)
	b, _ := g.lookup(deskBuds)
	waitUntil(t, func() bool { return state(a).Status == "connected" && state(b).Status == "connected" })
	if err := g.command(cmdArgs{Action: "disconnect", Address: deskSony}); err != nil {
		t.Fatal(err)
	}
	if b.current() == nil || a.current() != nil || !slices.Equal(loadConfig().Addresses, []string{deskBuds}) || loadConfig().Address != deskBuds {
		t.Fatal("explicit disconnect affected the remaining headset")
	}
	g.shutdown()
	if b.current() != nil {
		t.Fatal("shutdown left a link open")
	}
}

func TestDesktopLegacyAndFailedDial(t *testing.T) {
	desktopFakes(t)
	g := desktopHeadsets(config{Address: deskSony, AutoReconnect: new(false), HandsFree: new(false)})
	defer g.shutdown()
	a, _ := g.lookup(deskSony)
	waitUntil(t, func() bool { return state(a).Status == "connected" })
	if err := g.command(cmdArgs{Action: "connect", Address: laptop}); err != nil {
		t.Fatal(err)
	}
	b, _ := g.lookup(laptop)
	waitUntil(t, func() bool { return state(b).Error != "" })
	if a.current() == nil || state(a).Status != "connected" {
		t.Fatal("failed dial closed legacy connection")
	}
}

func TestDesktopRetryKeepsOtherSession(t *testing.T) {
	sony, buds := desktopFakes(t)
	open, oldUp := openLink, linkUp
	t.Cleanup(func() { linkUp = oldUp })
	var offline, waiting atomic.Bool
	offline.Store(true)
	openLink = func(addr string, uuid [16]byte) (io.ReadWriteCloser, error) {
		if addr == deskBuds && offline.Load() {
			return nil, errors.New("out of range")
		}
		return open(addr, uuid)
	}
	linkUp = func(addr string) bool {
		if addr == deskBuds {
			waiting.Store(true)
			return false
		}
		return true
	}
	g := desktopHeadsets(config{Address: deskSony, HandsFree: new(false)})
	defer g.shutdown()
	a, _ := g.lookup(deskSony)
	waitUntil(t, func() bool { return state(a).Status == "connected" })
	run := func(args cmdArgs) {
		t.Helper()
		if err := g.command(args); err != nil {
			t.Fatal(err)
		}
	}
	run(cmdArgs{Action: "connect", Address: deskBuds})
	waitUntil(t, waiting.Load)
	run(cmdArgs{Action: "block_source", Address: deskSony, MAC: laptop, On: true})
	offline.Store(false)
	run(cmdArgs{Action: "connect", Address: deskBuds})
	b, _ := g.lookup(deskBuds)
	waitUntil(t, func() bool { return state(b).Status == "connected" })
	if a.current() != sony || b.current() != buds {
		t.Fatal("retry replaced another connection")
	}
	showEQ := func() bool {
		t.Helper()
		var s struct {
			ShowEQ *bool `json:"show_eq"`
		}
		data, err := g.snapshotJSON()
		if err != nil || json.Unmarshal(data, &s) != nil || s.ShowEQ == nil {
			t.Fatalf("state without show_eq: %s", data)
		}
		return *s.ShowEQ
	}
	if showEQ() {
		t.Fatal("Home shows the equalizer by default")
	}
	run(cmdArgs{Action: "theme", Theme: "dark"})
	run(cmdArgs{Action: "show_eq", On: true})
	c := loadConfig()
	if len(c.Addresses) != 2 || !slices.Equal(c.Sources[deskSony], []string{laptop}) || len(c.Sources[deskBuds]) != 0 || c.Theme != "dark" || !c.ShowEQ {
		t.Fatalf("wrong connections or leaked rules: %+v", c)
	}
	if !showEQ() || !makeController(c, false).showEQ {
		t.Fatal("Show equalizer didn't apply or survive a restart")
	}
	g.shutdown()
	if a.current() != nil || b.current() != nil {
		t.Fatal("quit did not close both links")
	}
}

//go:build !android

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the same authenticated, framed streams used by the radio backends.
// Drive inventory ticks directly so tests don't depend on OS timers.
func testMember(t *testing.T, h *Headset, host bool, code string) *syncGroup {
	t.Helper()
	g := groupFor(h)
	ctx, cancel := context.WithCancel(context.Background())
	s := &syncGroup{ctx: ctx, cancel: cancel, owner: g, host: host, code: code, local: laptop}
	g.syncing = s
	t.Cleanup(g.shutdown)
	return s
}

func testLink(t *testing.T, host, client *syncGroup) net.Conn {
	t.Helper()
	a, b := net.Pipe()
	var wg sync.WaitGroup
	wg.Go(func() { host.serve(a) })
	wg.Go(func() { client.serve(b) })
	t.Cleanup(func() { a.Close(); b.Close(); wg.Wait() })
	waitUntil(t, func() bool { return client.owner.syncStatus().Count == 1 })
	return b
}

func syncFollower(addr string) *Headset {
	h := makeController(config{Address: addr, AutoReconnect: new(false)}, false)
	h.enabled = true
	return h
}

func TestBluetoothSyncMultipleControllers(t *testing.T) {
	sony, buds := desktopFakes(t)
	code := newSyncCode(laptop)
	// The desktop holds the Sony link. A second installation owns the Buds.
	hub := testMember(t, makeController(config{Address: deskSony, AutoReconnect: new(false)}, true), true, code)
	client := testMember(t, makeController(config{Address: deskBuds, AutoReconnect: new(false)}, true), false, code)
	third := testMember(t, syncFollower(deskBuds), false, code)
	hub.owner.byAddress[deskBuds] = syncFollower(deskBuds)
	client.owner.byAddress[deskSony] = syncFollower(deskSony)
	// A client-only headset should never appear at the hub.
	client.owner.byAddress[phone] = syncFollower(phone)
	testLink(t, hub, client)
	testLink(t, hub, third)
	tick := func() { hub.reconcile(); client.reconcile(); third.reconcile() }
	waitUntil(t, func() bool {
		tick()
		return state(client.owner.byAddress[deskSony]).Status == "connected" && state(third.owner.current).Kind == "galaxy"
	})
	if hub.owner.syncStatus().Common != 2 || third.owner.syncStatus().Common != 1 {
		t.Fatal("wrong common headset count")
	}
	hub.mu.Lock()
	for _, p := range hub.peers {
		if _, raw := p.devices[phone]; raw || p.devices[hub.id(phone)] != nil {
			t.Error("client-only address leaked")
		}
	}
	hub.mu.Unlock()
	command := func(s *syncGroup, a cmdArgs) {
		t.Helper()
		if err := s.owner.command(a); err != nil {
			t.Fatalf("%+v: %v", a, err)
		}
	}
	command(client, cmdArgs{Address: deskSony, Action: "noise", Mode: "ambient", Level: 12, Voice: true})
	command(third, cmdArgs{Address: deskBuds, Action: "noise", Mode: "ambient", Level: 1})
	if !sony.didSend(unhex("6817010101010c")) || !buds.didSend([]byte{budsNoiseControls, 2}) {
		t.Fatal("misrouted command")
	}
	if err := client.owner.command(cmdArgs{Address: deskSony, Action: "eq_preset", Preset: 7}); err == nil {
		t.Fatal("lost remote error")
	}
	command(client, cmdArgs{Address: deskSony, Action: "lock", MAC: phone})
	waitUntil(t, func() bool {
		tick()
		data, _ := client.owner.byAddress[deskSony].snapshotJSON()
		var v struct {
			Local, Lock string
			Remote      bool
		}
		json.Unmarshal(data, &v)
		return v.Remote && v.Lock == phone && v.Local == laptop
	})
	if !client.owner.byAddress[deskSony].heldElsewhere() {
		t.Fatal("ignored remote playback lock")
	}
	command(client, cmdArgs{Address: deskSony, Action: "lock"})
	command(client, cmdArgs{Address: deskSony, Action: "block_source", MAC: laptop, On: true})
	waitUntil(t, func() bool { tick(); return slices.Equal(client.owner.cfg.Sources[deskSony], []string{laptop}) })
	if !slices.Equal(loadConfig().Sources[deskSony], []string{laptop}) {
		t.Fatal("block not saved for takeover")
	}
	command(client, cmdArgs{Address: deskSony, Action: "block_source", MAC: laptop, On: false})
	waitUntil(t, func() bool { tick(); return len(client.owner.cfg.Sources[deskSony]) == 0 })
	for _, a := range []cmdArgs{{Action: "power_off"}, {Action: "device", Op: "unpair", MAC: phone}, {Action: "pairing_mode"}, {Action: "hands_free"}, {Action: "quit"}, {Action: "bluetooth_sync", Op: "stop"}, {Action: "mix"}, {Action: "group_hands_free"}} {
		a.Address = deskSony
		client.mu.Lock()
		p := client.peers[0]
		client.mu.Unlock()
		if p.request(a) == nil {
			t.Fatalf("allowed remote %s", a.Action)
		}
	}
	third.mu.Lock()
	p := third.peers[0]
	third.mu.Unlock()
	if p.request(cmdArgs{Action: "noise", Address: deskSony, Mode: "off"}) == nil {
		t.Fatal("controlled unshared headset")
	}
	// Even if the desktop no longer uses the Buds, they remain common to two members.
	command(hub, cmdArgs{Action: "disconnect", Address: deskBuds})
	tick()
	command(third, cmdArgs{Address: deskBuds, Action: "eq_preset", Preset: 3})
	if !buds.didSend([]byte{budsEqualizer, 3}) {
		t.Fatal("host failed to relay a client-only match")
	}
	command(hub, cmdArgs{Action: "block_headset", Address: deskSony, On: true})
	waitUntil(t, func() bool { tick(); return state(client.owner.byAddress[deskSony]).Status == "disconnected" })
	if state(third.owner.current).Status != "connected" {
		t.Fatal("blocking Sony interrupted Buds")
	}
}

func TestBluetoothSyncFailover(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	h := syncFollower(deskSony)
	h.autoReconnect = true
	client := testMember(t, h, false, code)
	src := syncFollower(deskSony)
	src.state = State{Kind: "sony", Status: "connected", Battery: &Battery{Level: 37}}
	src.link = &fakeHeadset{inbox: make(chan []byte, 1)}
	src.local = laptop
	hub := testMember(t, src, true, code)
	conn := testLink(t, hub, client)
	waitUntil(t, func() bool {
		hub.reconcile()
		client.reconcile()
		v := state(h)
		return v.Battery != nil && v.Battery.Level == 37
	})
	data, _ := h.snapshotJSON()
	var v struct{ Controller string }
	if json.Unmarshal(data, &v); v.Controller != laptop {
		t.Fatalf("controller %q not shared with the group", v.Controller)
	}
	conn.Close()
	waitUntil(t, func() bool { client.reconcile(); return h.current() != nil && state(h).Status == "connected" })
	if state(h).Battery.Level != 80 {
		t.Fatal("stale status after local takeover")
	}
}

// While the group's own host is offline, the next desktop hosts the group
// and steps down as soon as the host is back.
func TestBluetoothSyncStandIn(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	hub := testMember(t, syncFollower(deskSony), true, code)
	member := testMember(t, syncFollower(deskSony), false, code)
	g := member.owner
	hub.address, member.address, member.upstream = laptop, laptop, laptop
	g.cfg.Sync = &syncConfig{Code: code}
	hub.owner.groups.self = groupMember{ID: "hub", Name: "Laptop", Address: laptop, Platform: "windows"}
	g.groups.self = groupMember{ID: "mac", Name: "Mac", Address: phone, Platform: "darwin"}
	testLink(t, hub, member)
	waitUntil(t, func() bool {
		hub.reconcile()
		member.reconcile()
		g.edit.Lock()
		defer g.edit.Unlock()
		return slices.Equal(g.cfg.Sync.Hosts, []string{phone}) && g.cfg.Sync.Plan != nil
	})
	if c := loadConfig().Sync; c == nil || !slices.Equal(c.Hosts, []string{phone}) {
		t.Fatal("stand-in order not saved")
	}

	oldDial, oldListen, oldHost, oldAfter, oldEvery := dialGroup, listenGroup, hostAddress, failoverAfter, probeEvery
	t.Cleanup(func() {
		g.edit.Lock()
		g.stopSync()
		g.edit.Unlock()
		syncRoutines.Wait()
		dialGroup, listenGroup, hostAddress, failoverAfter, probeEvery = oldDial, oldListen, oldHost, oldAfter, oldEvery
	})
	failoverAfter, probeEvery = 0, 20*time.Millisecond
	hostAddress = func() string { return phone }
	const offline, stranger, back = 0, 1, 2
	var laptopState, listening atomic.Int32
	dialGroup = func(addr string, _ [16]byte) (io.ReadWriteCloser, error) {
		if addr != laptop || laptopState.Load() == offline {
			return nil, errors.New("offline")
		}
		a, b := net.Pipe()
		if laptopState.Load() == stranger {
			a.Close() // accepts the channel, but not this group's TLS
		} else {
			go hub.serve(a)
		}
		return b, nil
	}
	listenGroup = func(ctx context.Context, _ func(io.ReadWriteCloser)) error {
		listening.Add(1)
		defer listening.Add(-1)
		<-ctx.Done()
		return ctx.Err()
	}
	status := func() syncStatus {
		g.mu.RLock()
		defer g.mu.RUnlock()
		return g.syncStatus()
	}
	g.edit.Lock()
	g.stopSync()
	g.startSync()
	g.edit.Unlock()
	waitUntil(t, func() bool { return status().StandIn && listening.Load() == 1 })
	if st := status(); st.Mode != "join" || st.Code != "" {
		t.Fatalf("stand-in presented itself as the group host: %+v", st)
	}
	g.edit.Lock()
	_, _, editable, problem := g.groupInputs(groupMember{ID: "mac"})
	_, err := g.groupHost()
	g.edit.Unlock()
	if editable || problem != standInNotice || err == nil {
		t.Fatal("stand-in allowed broadcast group edits")
	}
	g.mu.RLock()
	first := g.syncing
	g.mu.RUnlock()
	laptopState.Store(stranger)
	time.Sleep(10 * probeEvery)
	g.mu.RLock()
	replaced := g.syncing != first
	g.mu.RUnlock()
	if replaced {
		t.Fatal("stood down for a computer outside the group")
	}
	laptopState.Store(back)
	waitUntil(t, func() bool { st := status(); return !st.StandIn && st.Count == 1 && listening.Load() == 0 })
}

func TestBluetoothSyncNamesOutdatedMembers(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	hub := testMember(t, syncFollower(deskBuds), true, code)
	client := testMember(t, syncFollower(deskSony), false, code)
	testLink(t, hub, client)
	waitUntil(t, func() bool {
		hub.reconcile()
		client.reconcile()
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.peers) == 1 && hub.peers[0].received
	})
	if p := hub.owner.syncStatus().Problem + client.owner.syncStatus().Problem; p != "" {
		t.Fatal("matching versions reported a problem:", p)
	}
	s := &syncGroup{host: true}
	older := &syncPeer{group: s, ctx: context.Background(), received: true, member: &groupMember{Name: "Desk"}}
	s.peers = []*syncPeer{older}
	if p := s.outdated(); !strings.Contains(p, "Update AudioMux on Desk") {
		t.Fatal("older member not named:", p)
	}
	older.protocol = syncProtocol + 1
	if p := s.outdated(); !strings.Contains(p, "Update AudioMux on this computer") {
		t.Fatal("newer member did not ask for an update here:", p)
	}
}

// A slow host or an impatient retry must not tear down the group.
func TestBluetoothSyncSlowCommandKeepsLink(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	hub := testMember(t, makeController(config{Address: deskSony, AutoReconnect: new(false)}, true), true, code)
	client := testMember(t, syncFollower(deskSony), false, code)
	testLink(t, hub, client)
	waitUntil(t, func() bool {
		hub.reconcile()
		client.reconcile()
		return state(client.owner.current).Status == "connected"
	})
	noise := cmdArgs{Address: deskSony, Action: "noise", Mode: "ambient", Level: 3}
	if err := client.owner.command(noise); err != nil {
		t.Fatal(err)
	}
	old := syncRequestTimeout
	syncRequestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { syncRequestTimeout = old })
	hub.owner.edit.Lock()
	unlock := sync.OnceFunc(hub.owner.edit.Unlock)
	t.Cleanup(unlock)
	if err := client.owner.command(noise); !errors.Is(err, errSyncTimeout) {
		t.Fatal("expected a timeout:", err)
	}
	if err := client.owner.command(noise); !errors.Is(err, errSyncBusy) {
		t.Fatal("retried before the host answered:", err)
	}
	unlock()
	syncRequestTimeout = old
	waitUntil(t, func() bool { return client.owner.command(noise) == nil })
	if client.owner.syncStatus().Count != 1 {
		t.Fatal("slow command dropped the group link")
	}
}

func TestBluetoothSyncAuthenticationAndBounds(t *testing.T) {
	code := newSyncCode(phone)
	if addr, err := parseSyncCode(code); err != nil || addr != phone {
		t.Fatal("bad group code roundtrip")
	}
	for _, bad := range []string{"", code + "!", code[1:], code[:20], "invalid-code"} {
		if _, err := parseSyncCode(bad); err == nil {
			t.Fatal("accepted invalid code")
		}
	}
	host := testMember(t, syncFollower(deskBuds), true, code)
	client := testMember(t, syncFollower(deskBuds), false, newSyncCode(phone))
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 2)
	go func() { done <- host.serve(a) }()
	go func() { done <- client.serve(b) }()
	for range 2 {
		select {
		case err := <-done:
			if !errors.Is(err, errSyncAuth) {
				t.Fatal("wrong key not reported as an authentication failure:", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("authentication stalled")
		}
	}
	for _, n := range []uint32{0, maxSyncFrame + 1, 1 << 31, 1<<31 | maxAudioPacket + 129} {
		if _, _, err := readSyncFrame(bytes.NewReader(binary.BigEndian.AppendUint32(nil, n))); err == nil || errors.Is(err, io.EOF) {
			t.Fatal("missing frame size guard")
		}
	}
	if validInventory(map[string]*sharedState{"bad": nil}) || validInventory(map[string]*sharedState{host.id(deskSony): {State: State{Kind: "sony", Status: "connected"}, Sources: []string{"bad"}}}) {
		t.Fatal("invalid inventory accepted")
	}
}

// A peer that accepts the channel but never answers, or drops it midway,
// must not send the user off to check a correct group code.
func TestBluetoothSyncHandshakeFailureIsNotAuth(t *testing.T) {
	code := newSyncCode(laptop)
	for _, hosting := range []bool{false, true} {
		s := testMember(t, syncFollower(deskBuds), hosting, code)
		for name, peer := range map[string]func(net.Conn){
			"silent":  func(c net.Conn) { io.Copy(io.Discard, c) },
			"dropped": func(c net.Conn) { c.Close() },
			"garbage": func(c net.Conn) { go io.Copy(io.Discard, c); c.Write([]byte("AT+BRSF=0\r\n")) },
		} {
			a, b := net.Pipe()
			go peer(b)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, err := s.handshake(ctx, a, hosting)
			cancel()
			a.Close()
			b.Close()
			if !errors.Is(err, errSyncSilent) {
				t.Errorf("hosting=%v %s peer: got %v", hosting, name, err)
			}
		}
	}
}

func TestBluetoothSyncSimultaneousLinksAndStop(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	first, second := syncFollower(deskSony), syncFollower(deskSony)
	for i, h := range []*Headset{first, second} {
		h.state = State{Status: "connected", Kind: "sony", Battery: &Battery{Level: 40 + i}}
		h.link = &fakeHeadset{inbox: make(chan []byte, 1)}
	}
	hub := testMember(t, first, true, code)
	member := testMember(t, second, false, code)
	testLink(t, hub, member)
	waitUntil(t, func() bool {
		hub.reconcile()
		member.reconcile()
		return first.current() != nil && second.current() == nil && state(second).Battery.Level == 40
	})
	member.owner.cfg.Sync = &syncConfig{Code: code}
	if err := member.owner.command(cmdArgs{Action: "theme", Theme: "dark"}); err != nil {
		t.Fatal(err)
	}
	if cfg := loadConfig(); cfg.Sync == nil || cfg.Sync.Code != code {
		t.Fatal("lost group membership on preferences change")
	}
	if err := member.owner.command(cmdArgs{Action: "bluetooth_sync", Op: "stop"}); err != nil {
		t.Fatal(err)
	}
	if state(second).Status != "disconnected" || loadConfig().Sync != nil {
		t.Fatal("leave did not clear mirror and saved group")
	}
	waitUntil(t, func() bool { return hub.owner.syncStatus().Count == 0 })
	if first.current() == nil {
		t.Fatal("leaving interrupted the owner's link")
	}
}

// Two clients select the same headset while the host is only a relay.
// Hold the first dial open, then reject it. The other client must wait
// for its turn, take over, and share the resulting session with the first.
func TestBluetoothSyncSerializesDials(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	host := testMember(t, syncFollower(deskBuds), true, code)
	a, b := syncFollower(deskSony), syncFollower(deskSony)
	first, second := testMember(t, a, false, code), testMember(t, b, false, code)
	testLink(t, host, first)
	testLink(t, host, second)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	sony := &fakeHeadset{inbox: make(chan []byte, 256)}
	var calls atomic.Int32
	openLink = func(_ string, u [16]byte) (io.ReadWriteCloser, error) {
		if u != serviceUUID {
			return nil, errors.New("unexpected protocol")
		}
		switch calls.Add(1) {
		case 1:
			<-release
			return nil, errControlUnavailable
		case 2:
			return sony, nil
		default:
			return nil, errors.New("duplicate dial")
		}
	}
	for _, h := range []*Headset{a, b} {
		h.mu.Lock()
		h.coordinated = true
		h.state.Kind = "sony"
		h.startLocked()
		h.mu.Unlock()
	}
	tick := func() { first.reconcile(); second.reconcile(); host.reconcile() }
	waitUntil(t, func() bool { tick(); return calls.Load() > 0 })
	for range 5 {
		tick()
		time.Sleep(20 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatal("two clients opened the same control channel concurrently")
	}
	unblock()
	waitUntil(t, func() bool {
		tick()
		return state(a).Status == "connected" && state(b).Status == "connected"
	})
	if calls.Load() != 2 || (a.current() == nil) == (b.current() == nil) {
		t.Fatal("expected one shared session after failover")
	}
}

func TestBluetoothSyncWaitingForHost(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	h := makeController(config{Sync: &syncConfig{Code: code}, Address: deskSony, AutoReconnect: new(false)}, true)
	member := testMember(t, h, false, code)
	member.started = time.Now()
	waitUntil(t, func() bool { _, _, ticket := h.inventory(); return ticket != "" })
	member.reconcile()
	_, _, ticket := h.inventory()
	if ticket == "" || ticket == channelInUse || h.current() != nil {
		t.Fatal("did not wait for sync on startup")
	}
	h.grant("obsolete")
	if _, _, now := h.inventory(); now != ticket {
		t.Fatal("stale grant authorized a different request")
	}
	member.started = time.Now().Add(-time.Minute)
	member.reconcile()
	waitUntil(t, func() bool { return state(h).Status == "connected" })
}

func TestBluetoothSyncExistingSessionPreventsDial(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	src := syncFollower(deskSony)
	src.state = State{Kind: "sony", Status: "connected", Battery: &Battery{Level: 54}}
	src.link = &fakeHeadset{inbox: make(chan []byte, 1)}
	host := testMember(t, src, true, code)
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) {
		t.Error("dialed despite an existing shared connection")
		return nil, errControlUnavailable
	}
	h := makeController(config{Sync: &syncConfig{Code: code}, Address: deskSony, AutoReconnect: new(false)}, true)
	member := testMember(t, h, false, code)
	testLink(t, host, member)
	waitUntil(t, func() bool {
		member.reconcile()
		host.reconcile()
		return state(h).Status == "connected"
	})
	if h.current() != nil || state(h).Battery.Level != 54 {
		t.Fatal("member did not use the existing connection")
	}
}

func TestBluetoothSyncCancelPendingDial(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	h := makeController(config{Sync: &syncConfig{Code: code}, Address: deskSony}, true)
	member := testMember(t, h, false, code)
	waitUntil(t, func() bool { _, _, ticket := h.inventory(); return ticket != "" })
	_, _, ticket := h.inventory()
	h.disconnect()
	h.grant(ticket)
	member.reconcile()
	waitUntil(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return !h.running && h.ticket == "" && h.link == nil && !h.enabled
	})
}

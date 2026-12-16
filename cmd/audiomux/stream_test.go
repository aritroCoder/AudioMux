//go:build !android

package main

import (
	"math"
	"net"
	"net/netip"
	"testing"
	"time"
)

func sine(frames int) []float32 {
	var out []float32
	for i := range frames {
		v := float32(0.5 * math.Sin(float64(i)*2*math.Pi*440/48000))
		out = append(out, v, -v)
	}
	return out
}

func maxError(a, b []float32) float64 {
	worst := 0.0
	for i := range a {
		worst = max(worst, math.Abs(float64(a[i]-b[i])))
	}
	return worst
}

func TestAudioCodecs(t *testing.T) {
	in := sine(960)
	out, hz, err := decodeAudio(nil, encodePCM16(in, 44100))
	if err != nil || hz != 44100 || len(out) != len(in) || maxError(in, out) > 1.0/16000 {
		t.Fatal("PCM round trip", err, hz, len(out))
	}
	var st [2]adpcmState
	long := sine(1920)
	encodeADPCM(&st, long[:1920], 24000)
	// Each packet carries its starting state, so a listener can join mid-stream.
	out, hz, err = decodeAudio(nil, encodeADPCM(&st, long[1920:], 24000))
	if err != nil || hz != 24000 || len(out) != 1920 || maxError(long[1920:], out) > 0.02 {
		t.Fatal("ADPCM round trip", err, hz, len(out), maxError(long[1920:], out))
	}
	if _, _, err := decodeAudio(nil, packetHeader(codecPCM16, streamRate, 0)); err != nil {
		t.Fatal("keepalive rejected")
	}
	for name, pkt := range map[string][]byte{
		"short":     {codecPCM16, 0, 0},
		"rate":      packetHeader(codecPCM16, 1000, 0),
		"codec":     append(packetHeader(9, streamRate, 4), 1, 2, 3, 4),
		"odd PCM":   append(packetHeader(codecPCM16, streamRate, 2), 1, 2),
		"bad index": append(packetHeader(codecADPCM, streamRate, 7), 0, 0, 99, 0, 0, 0, 0),
		"oversized": make([]byte, maxAudioPacket+1),
	} {
		if _, _, err := decodeAudio(nil, pkt); err == nil {
			t.Errorf("%s packet accepted", name)
		}
	}
}

func TestAudioHubPacketsAndHalfRate(t *testing.T) {
	var full, half [][]byte
	h := &audioHub{}
	h.subscribe(codecPCM16, func(p []byte) { full = append(full, p) })
	h.subscribe(codecADPCM, func(p []byte) { half = append(half, p) })
	h.publish(sine(2*packetFrames+1), 48000)
	if len(full) != 3 || len(half) != 1 || len(half[0]) != audioHeader+6+packetFrames {
		t.Fatal("unexpected packets", len(full), len(half))
	}
	// The odd frame waits for its pair.
	h.publish(sine(1), 48000)
	out, hz, _ := decodeAudio(nil, half[1])
	if hz != 24000 || len(out) != 2 {
		t.Fatal("odd frame lost", hz, len(out))
	}
}

func TestNetInputResamplesAndPrefersLAN(t *testing.T) {
	var n netInput
	var st [2]adpcmState
	if err := n.push(encodeADPCM(&st, sine(240), 24000), "bluetooth"); err != nil {
		t.Fatal(err)
	}
	if frames := len(n.buf) / 2; frames < 479 || frames > 481 || n.transport() != "bluetooth" {
		t.Fatal("resampled to", frames, n.transport())
	}
	before := len(n.buf)
	n.push(packetHeader(codecPCM16, streamRate, 0), "bluetooth")
	n.lan.Store(true)
	n.push(encodeADPCM(&st, sine(240), 24000), "bluetooth")
	if len(n.buf) != before {
		t.Fatal("keepalive or a duplicate Bluetooth copy added audio")
	}
	got := 0
	if n.read(func(s []float32) { got = len(s) }) != nil || got != before {
		t.Fatal("read lost audio")
	}
	n.last = time.Now().Add(-6 * time.Second)
	if n.read(func([]float32) {}) == nil || n.alive() {
		t.Fatal("stale stream stayed open")
	}
}

func TestLANAudioRequiresGroupCode(t *testing.T) {
	code := newSyncCode(laptop)
	hub := &audioHub{}
	sv, err := startAudioServer(code, "g1", hub)
	if err != nil {
		t.Fatal(err)
	}
	defer sv.stop()
	addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(sv.ln.Addr().(*net.TCPAddr).Port)).String()
	wrong := startAudioReceiver(newSyncCode(phone), "g1", []string{addr})
	defer wrong.stop()
	other := startAudioReceiver(code, "g2", []string{addr})
	defer other.stop()
	rc := startAudioReceiver(code, "g1", []string{addr})
	defer rc.stop()
	waitUntil(t, func() bool {
		hub.publish(sine(480), 44100)
		rc.in.mu.Lock()
		defer rc.in.mu.Unlock()
		return len(rc.in.buf) > 0 && rc.in.link == "lan"
	})
	if !rc.in.lan.Load() || wrong.in.alive() || other.in.alive() {
		t.Fatal("served audio without the group code or for another group")
	}
	sv.group.Store("g3")
	waitUntil(t, func() bool { return !rc.in.lan.Load() })
}

func TestCarrierPrefersSourceThenLowestID(t *testing.T) {
	member := func(id string, audio int, connected bool) groupMember {
		return groupMember{ID: id, Address: laptop, Audio: audio, Devices: []memberDevice{{Address: deskBuds, Connected: connected}}}
	}
	members := []groupMember{member("s", 1, false), member("b", 1, true), member("a", 1, true), member("A", 0, true)}
	if got := carrier("s", deskBuds, members); got != "a" {
		t.Fatal("carrier", got)
	}
	members[0].Devices[0].Connected = true
	if got := carrier("s", deskBuds, members); got != "s" {
		t.Fatal("source not preferred", got)
	}
	if got := carrier("s", deskSony, members); got != "s" {
		t.Fatal("unconnected device left the source", got)
	}
}

// A client sources the group. Another client without a LAN stream gets it
// over Bluetooth through the host.
func TestBluetoothAudioRelay(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	hub := testMember(t, syncFollower(deskSony), true, code)
	source := testMember(t, syncFollower(deskSony), false, code)
	listener := testMember(t, syncFollower(deskSony), false, code)
	source.owner.groups.serving, source.owner.cfg.Member = "g1", "src"
	rc := &audioReceiver{cancel: func() {}, source: "src"}
	listener.owner.groups.receivers = map[string]*audioReceiver{"g1": rc}
	testLink(t, hub, source)
	testLink(t, hub, listener)
	tick := func() { listener.reconcile(); hub.reconcile(); source.reconcile() }
	waitUntil(t, func() bool {
		tick()
		source.owner.playback.hub.publish(sine(480), 48000)
		rc.in.mu.Lock()
		defer rc.in.mu.Unlock()
		return len(rc.in.buf) > 0 && rc.in.link == "bluetooth"
	})
	// A former source is ignored after the group moves.
	moved := &headsetGroup{}
	moved.groups.receivers = map[string]*audioReceiver{"g1": {source: "new"}}
	moved.deliverAudio("g1", "src", encodePCM16(sine(10), 48000))
	if moved.groups.receivers["g1"].in.alive() {
		t.Fatal("accepted audio from another source")
	}
	// Once the LAN stream works, the source stops sending over Bluetooth.
	rc.in.lan.Store(true)
	waitUntil(t, func() bool {
		tick()
		source.owner.edit.Lock()
		defer source.owner.edit.Unlock()
		return len(source.listeners) == 0 && !source.owner.playback.hub.active()
	})
}

// The host broadcasts to a speaker that only a client is connected to.
// The client carries it: it receives the stream and plays it locally.
func TestBroadcastStreamsToCarrier(t *testing.T) {
	desktopFakes(t)
	code := newSyncCode(laptop)
	host := testMember(t, syncFollower(deskSony), true, code)
	client := testMember(t, syncFollower(deskSony), false, code)
	for _, s := range []*syncGroup{host, client} {
		g := s.owner
		g.playback.backend = &testMix{}
		g.playback.changed = make(chan struct{}, 1)
		g.playback.hub.changed = g.playback.changed
		g.groups.refreshed = time.Now().Add(time.Hour)
	}
	host.owner.cfg.Playback, host.owner.playback.capture = "virtual", "virtual"
	host.owner.groups.address, client.owner.groups.address = laptop, phone
	client.owner.groups.paired = []pairedDevice{{Address: deskBuds, Name: "Speaker", Connected: new(true)}}
	testLink(t, host, client)
	tick := func() {
		client.owner.reconcileGroups()
		client.reconcile()
		host.reconcile()
		host.owner.reconcileGroups()
		host.reconcile()
		client.reconcile()
	}
	waitUntil(t, func() bool { tick(); return len(host.owner.groupView().Members) == 2 })
	host.owner.edit.Lock()
	host.owner.cfg.Broadcast = &broadcastPlan{Version: 1, Groups: []broadcastGroup{
		{ID: "g1", Name: "Hub", Source: host.owner.cfg.Member, Devices: []string{deskBuds}, Active: true}}}
	host.owner.edit.Unlock()
	waitUntil(t, func() bool {
		tick()
		v := host.owner.groupView()
		i := len(v.Members) - 1
		return client.owner.playback.snapshot().Outputs[deskBuds] == "Routed" && v.Members[i].Links["g1"] != ""
	})
	if p := host.owner.playback.snapshot(); p.Source != "virtual" || p.Outputs[deskBuds] != "" {
		t.Fatal("the source played a device it isn't connected to", p)
	}
	// Firewalls may block the LAN path here. It is covered over loopback.
	host.owner.edit.Lock()
	served := host.owner.groups.server != nil
	host.owner.edit.Unlock()
	if !served {
		t.Fatal("the source did not serve its group on the local network")
	}
	host.owner.edit.Lock()
	host.owner.cfg.Broadcast = &broadcastPlan{Version: 2, Groups: []broadcastGroup{
		{ID: "g1", Name: "Hub", Source: host.owner.cfg.Member, Devices: []string{deskBuds}}}}
	host.owner.edit.Unlock()
	waitUntil(t, func() bool {
		tick()
		host.owner.edit.Lock()
		serving := host.owner.groups.server != nil
		host.owner.edit.Unlock()
		return len(client.owner.playback.snapshot().Outputs) == 0 && !serving && client.owner.bluetoothListens() == nil
	})
}

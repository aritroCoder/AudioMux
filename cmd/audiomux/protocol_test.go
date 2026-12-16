package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const phone, laptop = "AA:BB:CC:DD:EE:01", "AA:BB:CC:DD:EE:02"

// On macOS the real ones wait for the app's main run loop, which tests don't run.
// Fake headsets count as linked, so automatic dials go ahead.
func init() {
	hostAddress = func() string { return "" }
	linkUp = func(string) bool { return true }
	listPaired = func() ([]pairedDevice, error) { return nil, nil }
}

func unhex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

func TestFraming(t *testing.T) {
	// Matches the init packet captured from Sony's own app.
	if got := frame(kindCmd1, 0, []byte{0, 0}); !bytes.Equal(got, unhex("3e0c0000000002000 00e3c")) {
		t.Fatalf("init frame = %x", got)
	}
	tricky := []byte{0x3C, 0x3D, 0x3E, 0x00}
	wire := frame(kindCmd2, 1, tricky)
	if bytes.ContainsAny(wire[1:len(wire)-1], "\x3c\x3e") {
		t.Fatal("unescaped delimiter inside frame")
	}
	var d deframer
	if got := d.feed(append([]byte("junk"), wire[:5]...)); len(got) != 0 {
		t.Fatal("partial frame decoded")
	}
	got := d.feed(append(slices.Clone(wire[5:]), frame(kindAck, 0, nil)...))
	if len(got) != 2 || got[0].kind != kindCmd2 || got[0].seq != 1 || !bytes.Equal(got[0].payload, tricky) || got[1].kind != kindAck {
		t.Fatalf("deframed %+v", got)
	}
	corrupt := slices.Clone(wire)
	corrupt[len(corrupt)-2] ^= 1
	if got := (&deframer{}).feed(corrupt); len(got) != 0 {
		t.Fatal("corrupt frame accepted")
	}
}

func TestValidation(t *testing.T) {
	_, e1 := setNoise(0x17, "loud", 5, false)
	_, e2 := setNoise(0x17, "ambient", 21, false)
	_, e3 := setEQBands(0, []int{0, 0, 0, 0, 11})
	_, e4 := switchPlayback("nope")
	_, e5 := setEQPreset(7)
	for i, err := range []error{e1, e2, e3, e4, e5} {
		if err == nil {
			t.Errorf("case %d accepted invalid input", i)
		}
	}
	// Truncated/garbage notifications must never panic.
	var s State
	for n := range 40 {
		s.apply(kindCmd2, append([]byte{0x37, 0x00, 0x05}, bytes.Repeat([]byte{0x41}, n)...))
		s.apply(kindCmd2, append([]byte{0x07, 0x00, 0xFF}, bytes.Repeat([]byte{0x30}, n)...))
		s.apply(kindCmd1, append([]byte{0x05, 0x01, 0xFF}, bytes.Repeat([]byte{0x41}, n)...))
	}
}

// deviceList has the phone in slot 1, the laptop in laptopSlot (0 = not connected), and plays
// from the device in slot playing.
func deviceList(op, laptopSlot, playing byte) []byte {
	out := []byte{op, 0x00, 2}
	for _, d := range []struct {
		mac  string
		slot byte
		name string
	}{{phone, 1, "Pixel 8"}, {laptop, laptopSlot, "MacBook Air"}} {
		out = append(append(append(out, d.mac...), d.slot, byte(len(d.name))), d.name...)
	}
	return append(out, playing)
}

// Init, noise, support and pairing replies were captured from a real WH-CH720N on firmware 1.1.4;
// it ignores the 0x15 noise query and answers 0x17.
var replies = map[string]msg{
	string(msgInit.payload):        {kindCmd1, unhex("0100030010020000")},
	string(msgModel.payload):       {kindCmd1, append([]byte{0x05, 0x01, 9}, "WH-CH720N"...)},
	string(msgFirmware.payload):    {kindCmd1, append([]byte{0x05, 0x02, 5}, "1.1.4"...)},
	string(msgBattery.payload):     {kindCmd1, []byte{0x23, 0x00, 0x50, 0x01}},
	string(msgCodec.payload):       {kindCmd1, []byte{0x13, 0x02, 0x02}},
	string(getNoise(0x17).payload): {kindCmd1, unhex("6717010100000c")},
	string(msgEQ.payload):          {kindCmd1, []byte{0x57, 0x00, 0x10, 0x06, 12, 10, 10, 10, 10, 8}},
	string(msgT2Support.payload):   {kindCmd2, unhex("070003300231ff4125")},
	string(getDevices(0).payload):  {kindCmd2, deviceList(0x37, 0, 1)},
	string(getPairing(0).payload):  {kindCmd2, unhex("33000000")},
}

func TestRealDeviceList(t *testing.T) {
	var s State
	s.apply(kindCmd2, unhex("37000646343a32383a39443a35373a36373a4334010652544b5f425434383a45463a31433a33323a35413a3335000c41726974726127732053323438303a41393a39373a34323a38313a453800104172697472612d50572d38333432313841433a30373a37353a31463a41343a4432000c50574d4b464333484a594a3344433a39373a42413a42353a42363a42300007464953484e414b41343a45323a38373a42443a39363a3041000e504f434f204d362050726f20354701"))
	if len(s.Devices) != 6 || s.Devices[0] != (Device{"F4:28:9D:57:67:C4", "RTK_BT", true, true}) ||
		s.Devices[1] != (Device{"48:EF:1C:32:5A:35", "Aritra's S24", false, false}) || s.Devices[5].Name != "POCO M6 Pro 5G" {
		t.Fatalf("devices = %+v", s.Devices)
	}
}

// fakeHeadset plays the headset's side of the link.
type fakeHeadset struct {
	mu               sync.Mutex
	d                deframer
	sent             [][]byte
	acks, replied    int
	seq, expectSeq   byte
	badSeq           int
	inbox            chan []byte
	pending          []byte
	autoSwitch       byte
	deviceReply      []byte
	managePlayback   bool
	disconnectLaptop bool
	switchFailures   int
	restoreFails     int
	suppressState    bool
}

func (f *fakeHeadset) Write(data []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.d.feed(data) {
		if p.kind == kindAck {
			f.acks++
			continue
		}
		f.sent = append(f.sent, p.payload)
		if p.seq != f.expectSeq { // host must reuse the seq number our last ACK handed out
			f.badSeq++
		}
		f.expectSeq = 1 - p.seq
		f.inbox <- frame(kindAck, 1-p.seq, nil)
		if len(p.payload) == 3 && p.payload[0] == 0x38 && p.payload[1] == 0x01 {
			if p.payload[2] == 1 && f.restoreFails > 0 {
				f.restoreFails-- // ACK receipt, but reject restoration and report the old value
			} else {
				f.autoSwitch = p.payload[2]
			}
		}
		if f.disconnectLaptop && bytes.Equal(p.payload, append([]byte{0x3C, 0, 0}, laptop...)) {
			f.deviceReply = deviceList(0x37, 0, 1)
		}
		if bytes.Equal(p.payload, msgGetAutoSwitch.payload) {
			if !f.suppressState {
				f.replied++
				f.pushLocked(kindCmd2, []byte{0x37, 0x01, f.autoSwitch})
			}
		} else if bytes.Equal(p.payload, getDevices(0).payload) && f.deviceReply != nil {
			if !f.suppressState {
				f.replied++
				f.pushLocked(kindCmd2, slices.Clone(f.deviceReply))
			}
		} else if len(p.payload) == 19 && p.payload[0] == 0x3C && p.payload[1] == 1 && f.managePlayback {
			result := byte(0)
			if f.switchFailures > 0 {
				f.switchFailures--
				result = 3 // target isn't streaming yet
			} else {
				slot := byte(1)
				if string(p.payload[2:]) == laptop {
					slot = 2
				}
				f.deviceReply[len(f.deviceReply)-1] = slot
			}
			f.replied++
			f.pushLocked(kindCmd2, append([]byte{0x3D, 0x01, result}, p.payload[2:]...))
		} else if r, ok := replies[string(p.payload)]; ok {
			f.replied++
			f.pushLocked(r.kind, r.payload)
		}
	}
	return len(data), nil
}

func (f *fakeHeadset) pushLocked(kind byte, payload []byte) {
	f.inbox <- frame(kind, f.seq, payload)
	f.seq ^= 1
}

func (f *fakeHeadset) push(kind byte, payload []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A subsequent read-back reflects the latest device notification.
	if kind == kindCmd2 && len(payload) >= 3 && payload[0] == 0x39 && payload[1] == 0 {
		f.deviceReply = slices.Clone(payload)
		f.deviceReply[0] = 0x37
	}
	f.pushLocked(kind, payload)
}

func (f *fakeHeadset) Read(b []byte) (int, error) {
	if len(f.pending) == 0 {
		data, ok := <-f.inbox
		if !ok || data == nil {
			return 0, io.EOF
		}
		f.pending = data
	}
	n := copy(b, f.pending)
	f.pending = f.pending[n:]
	return n, nil
}

func (f *fakeHeadset) Close() error {
	f.inbox <- nil
	return nil
}

func (f *fakeHeadset) didSend(p []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.sent, func(s []byte) bool { return bytes.Equal(s, p) })
}

func waitUntil(t *testing.T, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal("timed out")
}

func state(h *Headset) State {
	b, _ := h.snapshotJSON()
	var s State
	json.Unmarshal(b, &s)
	return s
}

func TestSession(t *testing.T) {
	fake := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1}
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) { return fake, nil }
	h := newHeadset("AA:BB:CC:DD:EE:FF", false)
	waitUntil(t, func() bool { return state(h).Status == "connected" })

	s := state(h)
	if s.Model != "WH-CH720N" || s.Firmware != "1.1.4" || s.Codec != "AAC" {
		t.Errorf("info = %q %q %q", s.Model, s.Firmware, s.Codec)
	}
	if *s.Battery != (Battery{Level: 80, Charging: true}) || s.Noise == nil || *s.Noise != (Noise{Mode: "nc", Level: 12}) {
		t.Errorf("battery/noise = %+v %+v", s.Battery, s.Noise)
	}
	if s.EQ.Preset != 0x10 || s.EQ.Bass != 2 || !slices.Equal(s.EQ.Bands, []int{0, 0, 0, 0, -2}) {
		t.Errorf("eq = %+v", s.EQ)
	}
	want := []Device{{phone, "Pixel 8", true, true}, {laptop, "MacBook Air", false, false}}
	if !slices.Equal(s.Devices, want) || s.PairingMode {
		t.Errorf("devices = %+v pairing = %v", s.Devices, s.PairingMode)
	}
	fake.mu.Lock()
	if fake.acks != fake.replied || fake.badSeq != 0 {
		t.Errorf("acks %d for %d replies, %d bad sequence numbers", fake.acks, fake.replied, fake.badSeq)
	}
	fake.mu.Unlock()

	if err := h.command(cmdArgs{Action: "noise", Mode: "ambient", Level: 12, Voice: true}); err != nil {
		t.Fatal(err)
	}
	if !fake.didSend(unhex("68170101010 10c")) {
		t.Error("noise command not sent")
	}
	if err := h.command(cmdArgs{Action: "device", Op: "connect", MAC: laptop}); err != nil {
		t.Fatal(err)
	}
	if !fake.didSend(append([]byte{0x3C, 0x00, 0x01}, laptop...)) {
		t.Error("device connect not sent")
	}

	fake.push(kindCmd2, append([]byte{0x3D, 0x01, 0x00}, laptop...)) // playback moved to the laptop
	waitUntil(t, func() bool { return state(h).Devices[1].Playing })
	if n := state(h).Notice; n == nil || n.Text != "Playback switched" {
		t.Errorf("notice = %+v", n)
	}

	autoSwitch := func(on bool) func() bool {
		return func() bool { s := state(h); return s.AutoSwitch != nil && *s.AutoSwitch == on }
	}
	waitUntil(t, autoSwitch(true))
	// Locked to the phone: once it holds playback, the headset stops auto-switching; unlocking
	// turns it back on.
	fake.push(kindCmd2, deviceList(0x39, 2, 1))
	waitUntil(t, func() bool { return state(h).Devices[0].Playing })
	if err := h.setLock(phone); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, autoSwitch(false))
	h.setLock("")
	waitUntil(t, autoSwitch(true))
	// Unlocking before the lock's "off" goes out must not leave auto-switch off.
	h.setLock(phone)
	h.setLock("")
	time.Sleep(300 * time.Millisecond)
	if !autoSwitch(true)() {
		t.Error("quick Lock then Unlock left auto-switch off")
	}

	// If the laptop takes over anyway, playback is switched back.
	back, _ := switchPlayback(phone)
	h.setLock(phone)
	waitUntil(t, autoSwitch(false))
	fake.push(kindCmd2, deviceList(0x39, 2, 2))
	waitUntil(t, func() bool { return fake.didSend(back.payload) })
	if err := h.command(cmdArgs{Action: "play_here", MAC: laptop}); err == nil {
		t.Error("play_here to another device succeeded while locked")
	}

	fake.Close() // link drop ends the session
	waitUntil(t, func() bool { return state(h).Status != "connected" })
}

func TestExternalFixKept(t *testing.T) {
	h := &Headset{address: "AA:BB:CC:DD:EE:FF", lock: phone, state: State{fixable: true, AutoSwitch: new(false),
		Devices: []Device{{MAC: phone, Connected: true, Playing: true}}}}
	if m := h.fixMsg(); m != nil {
		t.Errorf("lock resent a fix already on the headset: %v", m)
	}
	h.lock = ""
	if m := h.fixMsg(); m != nil {
		t.Errorf("unlock undid a fix set elsewhere: %v", m)
	}
}

func TestControlUnavailableRecovery(t *testing.T) {
	old := openLink
	t.Cleanup(func() { openLink = old })
	fake := &fakeHeadset{inbox: make(chan []byte, 256)}
	attempts := 0
	openLink = func(_ string, u [16]byte) (io.ReadWriteCloser, error) {
		if u != serviceUUID {
			t.Error("tried an unrelated service for a known Sony headset")
			return nil, errors.New("wrong service")
		}
		attempts++
		if attempts == 1 {
			return nil, errControlUnavailable
		}
		return fake, nil
	}
	h := makeController(config{Address: laptop, AutoReconnect: new(false)}, false)
	h.state.Kind = "sony" // previous session dropped, Bluetooth stayed up
	defer h.disconnect()
	if err := h.connect(laptop); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return state(h).Error != "" })
	if s := state(h); s.Status != "disconnected" || s.Error != errControlUnavailable.Error() {
		t.Fatalf("misleading control failure: %+v", s)
	}
	if err := h.connect(laptop); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return state(h).Status == "connected" })
	if s := state(h); s.Error != "" || s.Battery == nil {
		t.Fatalf("failed to refresh after recovery: %+v", s)
	}
}

func TestControlUnavailableOnSecondService(t *testing.T) {
	old := openLink
	t.Cleanup(func() { openLink = old })
	openLink = func(_ string, u [16]byte) (io.ReadWriteCloser, error) {
		if u == budsUUID {
			return nil, errControlUnavailable
		}
		return nil, errors.New("Sony service missing")
	}
	h := &Headset{address: laptop, enabled: true}
	if _, _, err := h.dial(laptop); !errors.Is(err, errControlUnavailable) {
		t.Fatalf("lost Galaxy Buds control error: %v", err)
	}
}

func TestDisconnectWhileDialing(t *testing.T) {
	fake := &fakeHeadset{inbox: make(chan []byte, 256)}
	dialing, release := make(chan struct{}), make(chan struct{})
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) { close(dialing); <-release; return fake, nil }
	h := newHeadset("AA:BB:CC:DD:EE:FF", false)
	<-dialing
	h.disconnect()
	close(release)
	waitUntil(t, func() bool {
		return state(h).Status == "disconnected" && len(fake.inbox) == 1
	})
	if h.current() != nil || len(fake.inbox) != 1 { // only Close's EOF marker: nothing was sent
		t.Error("link used after Disconnect")
	}
}

// Automatic dials wait for the OS link, so a device outside the headset's two slots never pages it.
// A failed dial waits out its backoff, unless the link comes up again.
func TestRedialOnLinkUp(t *testing.T) {
	var mu sync.Mutex
	dials, up := 0, false
	count := func() int { mu.Lock(); defer mu.Unlock(); return dials }
	setUp := func(v bool) { mu.Lock(); up = v; mu.Unlock() }
	oldOpen, oldUp, oldPoll := openLink, linkUp, linkPoll
	t.Cleanup(func() { openLink, linkUp, linkPoll = oldOpen, oldUp, oldPoll })
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		return nil, errors.New("unreachable")
	}
	linkUp = func(string) bool { mu.Lock(); defer mu.Unlock(); return up }
	linkPoll = 10 * time.Millisecond
	h := newHeadset("AA:BB:CC:DD:EE:FF", true)
	stopHeadset(t, h)

	time.Sleep(100 * time.Millisecond)
	if count() != 0 {
		t.Fatal("paged a headset the OS isn't linked to")
	}
	if s := state(h); s.Status != "disconnected" || s.Error != waitingForLink {
		t.Fatalf("state while waiting for the link = %+v", s)
	}
	setUp(true)
	waitUntil(t, func() bool { return count() == 2 }) // Sony, then Galaxy Buds service
	time.Sleep(100 * time.Millisecond)
	if count() != 2 {
		t.Fatal("redialled before the backoff while the link merely stayed up")
	}
	setUp(false)
	time.Sleep(50 * time.Millisecond)
	setUp(true)
	start := time.Now()
	waitUntil(t, func() bool { return count() == 4 })
	if time.Since(start) > time.Second {
		t.Errorf("link up took %v to redial; the backoff is 4s", time.Since(start))
	}
}

// The headset gives its control channel to the newest opener. The device it was taken from must
// not take it back, or two controllers swap it forever and jam the headset.
func TestYieldsWhenTakenOver(t *testing.T) {
	var mu sync.Mutex
	var fakes []*fakeHeadset
	up := true
	dials := func() int { mu.Lock(); defer mu.Unlock(); return len(fakes) }
	setUp := func(v bool) { mu.Lock(); up = v; mu.Unlock() }
	oldOpen, oldUp, oldPoll := openLink, linkUp, linkPoll
	t.Cleanup(func() { openLink, linkUp, linkPoll = oldOpen, oldUp, oldPoll })
	openLink = func(string, [16]byte) (io.ReadWriteCloser, error) {
		mu.Lock()
		defer mu.Unlock()
		f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1}
		fakes = append(fakes, f)
		return f, nil
	}
	linkUp = func(string) bool { mu.Lock(); defer mu.Unlock(); return up }
	linkPoll = 10 * time.Millisecond
	h := newHeadset("AA:BB:CC:DD:EE:FF", true)
	stopHeadset(t, h)
	waitUntil(t, func() bool { return state(h).Status == "connected" })

	mu.Lock()
	fakes[0].inbox <- nil // another device opened the channel
	mu.Unlock()
	waitUntil(t, func() bool { return state(h).Error == takenOver })
	time.Sleep(2500 * time.Millisecond) // past the 2s reconnect backoff
	if dials() != 1 {
		t.Fatal("took the controls back while the other device holds them")
	}
	setUp(false)
	waitUntil(t, func() bool { return state(h).Error == waitingForLink })
	setUp(true)
	waitUntil(t, func() bool { return dials() == 2 && state(h).Status == "connected" })
}

// Stop a controller and wait for its loop to exit before stubbed globals are restored.
func stopHeadset(t *testing.T, h *Headset) {
	t.Cleanup(func() {
		h.disconnect()
		waitUntil(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.running })
	})
}

// fakeBuds plays a Galaxy Buds Core's side of the link; Read and Close come from fakeHeadset.
// Like the real ones, it ignores AMBIENT_VOLUME.
type fakeBuds struct {
	fakeHeadset
	bd  budsDeframer
	sku string
}

func (f *fakeBuds) Write(data []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.bd.feed(data) {
		f.sent = append(f.sent, append([]byte{p.kind}, p.payload...))
		switch p.kind {
		case budsSKU:
			f.inbox <- budsFrame(budsSKU, []byte(f.sku+f.sku))
		case budsNoiseControls, budsEqualizer:
			f.inbox <- budsFrame(budsAck, []byte{p.kind, p.payload[0]})
		}
	}
	return len(data), nil
}

func TestBuds(t *testing.T) {
	// GalaxyBudsClient's notes quote this status frame with CRC bytes 0F F3 on the wire.
	status := unhex("02004b5f01000000010500020013")
	wire := budsFrame(budsExtStatus, status)
	if !bytes.HasSuffix(wire, unhex("0ff3dd")) {
		t.Fatalf("frame = %x", wire)
	}
	corrupt := slices.Clone(wire)
	corrupt[5] ^= 1
	var d budsDeframer
	got := d.feed(slices.Concat([]byte{0x00, 0xFD, 0x01, 0x00}, corrupt, wire[:6]))
	if got = append(got, d.feed(wire[6:])...); len(got) != 1 || got[0].kind != budsExtStatus || !bytes.Equal(got[0].payload, status) {
		t.Fatalf("deframed %+v", got)
	}
	// Truncated/garbage messages must never panic.
	s := State{buds: &budsModels[0]}
	for n := range 50 {
		for _, id := range []byte{budsExtStatus, budsStatus, budsNoiseUpdate, budsAck, budsSKU, budsFW} {
			s.budsApply(id, bytes.Repeat([]byte{0xFF}, n))
		}
	}

	// Captured from a real Buds Core on firmware R410XXU0AYI2, pushed as soon as the link opens:
	// both earbuds 100%, left worn and right in the case, case 97%, EQ off, noise control off,
	// noise control with one earbud off.
	ext := unhex("000a64640101136100003f22000042014201000004660000001000010001110201000001010100009d0e0100010000000000000000000001")
	fw := unhex("1010523431305858553041594932000000000000000052343130585855304159493200000000000000000101")
	fake := &fakeBuds{fakeHeadset: fakeHeadset{inbox: make(chan []byte, 256)}, sku: "SM-R410NZKAINU"}
	var tried [][16]byte
	openLink = func(_ string, uuid [16]byte) (io.ReadWriteCloser, error) {
		tried = append(tried, uuid)
		if uuid != budsUUID {
			return nil, errors.New("service not found")
		}
		fake.inbox <- budsFrame(budsExtStatus, ext)
		fake.inbox <- budsFrame(budsFW, fw)
		return fake, nil
	}
	h := newHeadset("AA:BB:CC:DD:EE:FF", false)
	waitUntil(t, func() bool { return state(h).Status == "connected" })

	s = state(h)
	if !slices.Equal(tried, [][16]byte{serviceUUID, budsUUID}) || s.Kind != "galaxy" || s.Model != "Galaxy Buds Core" || s.Firmware != "R410XXU0AYI2" {
		t.Errorf("tried %x, kind %q, model %q, firmware %q", tried, s.Kind, s.Model, s.Firmware)
	}
	if *s.Battery != (Battery{Level: 100, Left: 100, Right: 100, Case: 97}) || *s.Noise != (Noise{Mode: "off", Level: 1, Max: 1, NoVoice: true}) || s.EQ.Preset != 0 {
		t.Errorf("battery/noise/eq = %+v %+v %+v", s.Battery, s.Noise, s.EQ)
	}
	if !fake.didSend(append([]byte{budsManagerInfo}, msgBudsManager.payload...)) {
		t.Error("manager info not sent")
	}

	if err := h.command(cmdArgs{Action: "noise", Mode: "ambient", Level: 1}); err != nil {
		t.Fatal(err)
	}
	if !fake.didSend([]byte{budsNoiseControls, 2}) {
		t.Error("noise command not sent")
	}
	if n := state(h).Notice; n == nil || !strings.Contains(n.Text, "both earbuds") {
		t.Errorf("one-earbud notice = %+v", n)
	}
	if err := h.command(cmdArgs{Action: "eq_preset", Preset: 5}); err != nil {
		t.Fatal(err)
	}
	if s = state(h); *s.Noise != (Noise{Mode: "ambient", Level: 1, Max: 1, NoVoice: true}) || s.EQ.Preset != 5 {
		t.Errorf("after commands: noise %+v, eq %+v", s.Noise, s.EQ)
	}
	for _, a := range []cmdArgs{{Action: "noise", Mode: "ambient", Level: 2}, {Action: "eq_preset", Preset: 6}, {Action: "power_off"}} {
		if h.command(a) == nil {
			t.Errorf("%+v accepted", a)
		}
	}

	fake.Close()
	waitUntil(t, func() bool { return state(h).Status != "connected" })

	// Buds Live speak the same service with another status layout: refused once their SKU is in.
	fake = &fakeBuds{fakeHeadset: fakeHeadset{inbox: make(chan []byte, 256)}, sku: "SM-R180NZKAXSA"}
	h = newHeadset("AA:BB:CC:DD:EE:FF", false)
	waitUntil(t, func() bool { return strings.Contains(state(h).Error, "aren't supported") })
	if s := state(h); s.Status != "disconnected" || s.Model != "" {
		t.Errorf("Buds Live: status %q, model %q", s.Status, s.Model)
	}
}

func TestPopupOrigin(t *testing.T) {
	work := image.Rect(0, 0, 1920, 1140) // a 1920×1200 screen with a 60 px taskbar along the bottom
	size := image.Pt(475, 525)
	for _, c := range []struct {
		name   string
		anchor image.Point
		work   image.Rectangle
		want   image.Point
	}{
		{"bottom taskbar, right corner", image.Pt(1700, 1170), work, image.Pt(1433, 603)},
		{"bottom taskbar, middle", image.Pt(960, 1170), work, image.Pt(723, 603)},
		{"top panel", image.Pt(1500, 14), image.Rect(0, 28, 1920, 1200), image.Pt(1263, 40)},
		{"left taskbar", image.Pt(20, 600), image.Rect(48, 0, 1920, 1200), image.Pt(60, 63)},
		{"second monitor to the left", image.Pt(-300, 1060), image.Rect(-1280, 0, 0, 1024), image.Pt(-537, 487)},
		{"screen narrower than the popup", image.Pt(380, 590), image.Rect(0, 0, 400, 560), image.Pt(12, 23)},
	} {
		if got := popupOrigin(c.anchor, size, c.work); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestServerGuards(t *testing.T) {
	// The accepted disconnect command persists the desktop connection list.
	oldDir := configDir
	configDir = t.TempDir()
	t.Cleanup(func() { configDir = oldDir })
	srv := handler(&Headset{state: State{Status: "disconnected"}, wake: make(chan struct{}, 1)})
	do := func(host, ctype, body string) int {
		r := httptest.NewRequest("POST", "http://"+host+"/api/command", strings.NewReader(body))
		r.Header.Set("Content-Type", ctype)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w.Code
	}
	cases := []struct {
		host, ctype, body string
		want              int
	}{
		{"evil.example:8765", "application/json", `{"action":"disconnect"}`, http.StatusForbidden},
		{"127.0.0.1:8765", "text/plain", `{"action":"disconnect"}`, http.StatusUnsupportedMediaType},
		{"127.0.0.1:8765", "application/json", `{"action":"connect","address":"nope"}`, http.StatusBadRequest},
		{"127.0.0.1:8765", "application/json", `{"action":"noise","level":1.5}`, http.StatusBadRequest},
		{"127.0.0.1:8765", "application/json", `{"action":"theme","theme":"neon"}`, http.StatusBadRequest},
		{"localhost:8765", "application/json", `{"action":"disconnect"}`, http.StatusOK},
	}
	for _, c := range cases {
		if got := do(c.host, c.ctype, c.body); got != c.want {
			t.Errorf("%s %s %s: got %d, want %d", c.host, c.ctype, c.body, got, c.want)
		}
	}
}

func TestIsAudio(t *testing.T) {
	for cod, want := range map[uint32]bool{0x240404: true, 0x240414: true, 0x5A020C: false, 0x7A010C: false, 0: true} {
		if isAudio(cod) != want {
			t.Errorf("isAudio(%#x) = %v", cod, !want)
		}
	}
}

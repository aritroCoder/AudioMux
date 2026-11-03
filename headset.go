package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const keepalive = 30 * time.Second

// While playback is locked, the device list is polled this often in case the headset switches
// sources without sending a notification.
const lockPoll = 3 * time.Second

// While waiting to reconnect, the OS is asked this often whether the headset's link is up.
var linkPoll = 2 * time.Second

// openLink, linkUp and hostAddress are swapped out by the tests for a fake headset.
var openLink, linkUp, hostAddress = dial, osLinkUp, localAddress

type cmdArgs struct {
	Action  string `json:"action"`
	Address string `json:"address"`
	On      bool   `json:"on"`
	Mode    string `json:"mode"`
	Level   int    `json:"level"`
	Voice   bool   `json:"voice"`
	Preset  int    `json:"preset"`
	Bass    int    `json:"bass"`
	Bands   []int  `json:"bands"`
	Op      string `json:"op"`
	MAC     string `json:"mac"`
	Theme   string `json:"theme"`
}

// Headset keeps the control link up, tracks state, and runs commands.
type Headset struct {
	mu            sync.Mutex
	state         State
	address       string
	local         string // this computer's Bluetooth address, learned on connect
	lock          string // source device playback is held on; "" = let the headset switch freely
	autoReconnect bool
	theme         string // the dashboard's appearance: "" follows the OS, or "light" / "dark"
	enabled       bool
	link          io.ReadWriteCloser
	buds          bool // the link speaks the Galaxy Buds protocol; also which service to dial first
	seq           byte
	want          byte // Galaxy Buds: ID of the message whose reply (or ACK) answers the pending request

	reqMu   sync.Mutex // the headset handles one command at a time
	fixMu   sync.Mutex // one syncAutoSwitch at a time
	writeMu sync.Mutex
	ack     chan struct{}
	wake    chan struct{}
}

func newHeadset(address string, autoReconnect bool) *Headset {
	h := &Headset{
		state: State{Status: "disconnected"}, address: address, autoReconnect: autoReconnect, enabled: address != "",
		ack: make(chan struct{}, 1), wake: make(chan struct{}, 1),
	}
	go h.run()
	return h
}

// ---- public API (called from HTTP handlers) -------------------------------------------------

func (h *Headset) snapshotJSON() ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return json.Marshal(struct {
		State
		Address       string `json:"address"`
		Local         string `json:"local,omitempty"`
		Lock          string `json:"lock,omitempty"`
		AutoReconnect bool   `json:"auto_reconnect"`
		Theme         string `json:"theme"`
		Enabled       bool   `json:"enabled"`
	}{h.state, h.address, h.local, h.lock, h.autoReconnect, h.theme, h.enabled})
}

func (h *Headset) setTheme(t string) error {
	if t != "" && t != "light" && t != "dark" {
		return errors.New("unknown theme")
	}
	h.mu.Lock()
	h.theme = t
	h.mu.Unlock()
	return nil
}

// setLock holds playback on the device with this MAC. Headsets with source switch control are
// told to stop auto-switching, so other devices never take over; on the rest, playback is
// switched straight back when it moves. An empty MAC removes the lock.
func (h *Headset) setLock(mac string) error {
	if mac != "" {
		if err := checkMAC(mac); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.lock = mac
	h.mu.Unlock()
	go h.syncAutoSwitch()
	return nil
}

// syncAutoSwitch sends whatever fixMsg asks for. One runs at a time and decides from the lock as
// it is then, so a quick Lock then Unlock can't land its commands in the wrong order.
func (h *Headset) syncAutoSwitch() {
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	h.mu.Lock()
	m := h.fixMsg()
	h.mu.Unlock()
	if m != nil {
		h.do(m...)
	}
}

// fixMsg returns the commands that bring the headset's auto-switch in line with the lock: off
// while the locked device holds playback, on while another device does (so it can be switched
// back), and on again after unlocking. If this app never turned it off, it's left alone, so a
// fix set from another computer or Sound Connect isn't undone. A value is asked for once until
// the wanted value changes, so a headset that refuses it (mid-call, say) can't start a
// set/read-back loop. Call with h.mu held.
func (h *Headset) fixMsg() []msg {
	s, now := &h.state, playingFrom(h.state.Devices)
	want := true
	switch {
	case !s.fixable || s.AutoSwitch == nil:
		return nil
	case h.lock != "" && now != "":
		want = now != h.lock
	case h.lock != "" || s.autoSwitchWant == nil || *s.autoSwitchWant:
		return nil // nothing playing yet, or unlocked and not ours to restore
	}
	if s.autoSwitchWant != nil && *s.autoSwitchWant == want {
		return nil
	}
	if *s.AutoSwitch == want {
		s.autoSwitchWant = nil // already there, maybe set elsewhere: nothing of ours to restore
		return nil
	}
	s.autoSwitchWant = &want
	return []msg{setAutoSwitch(want), msgGetAutoSwitch}
}

func (h *Headset) connect(address string) error {
	if err := checkMAC(address); err != nil {
		return err
	}
	h.mu.Lock()
	h.address, h.enabled = address, true
	h.mu.Unlock()
	h.drop()
	poke(h.wake)
	return nil
}

func (h *Headset) disconnect() {
	h.mu.Lock()
	h.enabled = false
	h.mu.Unlock()
	h.drop()
}

func (h *Headset) setAutoReconnect(on bool) {
	h.mu.Lock()
	h.autoReconnect = on
	h.mu.Unlock()
	poke(h.wake)
}

func (h *Headset) command(a cmdArgs) error {
	h.mu.Lock()
	buds := h.buds
	h.mu.Unlock()
	if buds {
		return h.budsCommand(a)
	}
	var m msg
	var err error
	switch a.Action {
	case "noise":
		h.mu.Lock()
		sub := cmp.Or(h.state.noiseSub, noiseSubs[0])
		h.mu.Unlock()
		if m, err = setNoise(sub, a.Mode, a.Level, a.Voice); err == nil {
			err = h.do(m, getNoise(sub))
		}
		return err
	case "eq_preset":
		if m, err = setEQPreset(a.Preset); err == nil {
			err = h.do(m, msgEQ)
		}
		return err
	case "eq_bands":
		if m, err = setEQBands(a.Bass, a.Bands); err == nil {
			err = h.do(m, msgEQ)
		}
		return err
	case "power_off":
		return h.do(msgPowerOff)
	case "refresh":
		if h.current() == nil {
			return errors.New("headset is not connected")
		}
		h.refresh()
		return nil
	}
	h.mu.Lock()
	kind, lock := h.state.peripheral, h.lock
	h.mu.Unlock()
	if kind == nil {
		return errors.New("this headset doesn't expose device management")
	}
	switch a.Action {
	case "device":
		m, err = deviceAction(*kind, a.Op, a.MAC)
	case "play_here":
		if lock != "" && !strings.EqualFold(a.MAC, lock) {
			return errors.New("playback is locked to another device; unlock it first")
		}
		m, err = switchPlayback(a.MAC)
	case "pairing_mode":
		return h.do(setPairing(*kind, a.On), getPairing(*kind))
	default:
		return errors.New("unknown action")
	}
	if err != nil {
		return err
	}
	return h.do(m, getDevices(*kind))
}

// ---- connection loop ------------------------------------------------------------------------

func (h *Headset) run() {
	backoff := 2 * time.Second
	for {
		h.mu.Lock()
		address, enabled := h.address, h.enabled
		h.mu.Unlock()
		if !enabled || address == "" {
			<-h.wake
			continue
		}
		h.update(func(s *State) { s.Status, s.Error = "connecting", "" })
		l, buds, err := h.dial(address)
		local := ""
		if err == nil {
			local = hostAddress()
		}
		// Checked and installed under one lock: Disconnect or Connect pressed mid-dial can only
		// drop() a link it can see.
		h.mu.Lock()
		stale := !h.enabled || h.address != address
		if err == nil && !stale {
			h.local, h.link, h.seq, h.buds, h.state = local, l, 0, buds, State{Kind: "sony", Status: "connecting"}
			if buds {
				h.state.Kind, h.state.NoDeviceList = "galaxy", true
			}
		}
		h.mu.Unlock()
		if err == nil && stale {
			l.Close()
			h.update(func(s *State) { s.Status = "disconnected" })
			continue
		}
		if err != nil {
			h.update(func(s *State) { s.Status, s.Error = "disconnected", "Could not reach headset: "+err.Error() })
			backoff = min(backoff*2, time.Minute)
		} else {
			backoff = 2 * time.Second
			reason := h.session(l, buds)
			h.mu.Lock()
			h.state.Status = "disconnected"
			if !h.enabled {
				h.state.Error = ""
			} else if h.state.Error == "" {
				h.state.Error = reason
			}
			h.mu.Unlock()
		}
		h.mu.Lock()
		auto := h.autoReconnect
		h.mu.Unlock()
		if !auto { // sit idle until the user presses Connect again
			<-h.wake
			continue
		}
		h.wait(backoff, address)
	}
}

// wait sleeps for d, but returns early when Connect is pressed or the OS reports the headset's
// Bluetooth link coming up: the PC woke from standby, or another device freed a multipoint slot.
func (h *Headset) wait(d time.Duration, address string) {
	up := linkUp(address)
	t := time.NewTicker(linkPoll)
	defer t.Stop()
	for end := time.After(d); ; {
		select {
		case <-h.wake:
			return
		case <-end:
			return
		case <-t.C:
			was := up
			if up = linkUp(address); up && !was {
				return
			}
		}
	}
}

// dial opens the Sony control service, or failing that the Galaxy Buds one; whichever answered
// last time goes first. On failure it returns the first service's error.
func (h *Headset) dial(address string) (io.ReadWriteCloser, bool, error) {
	h.mu.Lock()
	buds := h.buds
	h.mu.Unlock()
	uuids := map[bool][16]byte{false: serviceUUID, true: budsUUID}
	l, err := openLink(address, uuids[buds])
	if err == nil {
		return l, buds, nil
	}
	if l, err2 := openLink(address, uuids[!buds]); err2 == nil {
		return l, !buds, nil
	}
	return nil, buds, err
}

// session runs a link run() has already installed as h.link.
func (h *Headset) session(l io.ReadWriteCloser, buds bool) string {
	var d deframer
	var bd budsDeframer
	feed, handle := d.feed, h.handle
	if buds {
		feed, handle = bd.feed, h.budsHandle
		go h.budsInit(l)
	} else {
		go h.initialise(l)
	}
	buf := make([]byte, 4096)
	reason := "Headset closed the connection"
	for {
		n, err := l.Read(buf)
		for _, p := range feed(buf[:n]) {
			handle(l, p)
		}
		if err != nil {
			if err != io.EOF && !errors.Is(err, os.ErrClosed) {
				reason = "Connection lost: " + err.Error()
			}
			break
		}
	}
	h.mu.Lock()
	h.link = nil
	h.mu.Unlock()
	poke(h.ack)
	l.Close()
	return reason
}

func (h *Headset) initialise(l io.ReadWriteCloser) {
	// Headsets sometimes ignore the first init, hence the retries.
	if !h.request(msgInit, 3) || !h.waitFor(2*time.Second, func(s *State) bool { return s.table2 != nil }) {
		h.fail(l, "Headset didn't answer the control handshake")
		return
	}
	h.refresh()
	h.mu.Lock()
	if h.link == l {
		h.state.Status = "connected"
	}
	h.mu.Unlock()
	t := time.NewTicker(lockPoll)
	defer t.Stop()
	for n := 1; ; n++ {
		<-t.C
		if h.current() != l {
			return
		}
		due := n%int(keepalive/lockPoll) == 0
		if due && !h.request(msgBattery, 1) {
			l.Close() // silent link: force a reconnect instead of showing stale data
			return
		}
		h.mu.Lock()
		locked := h.lock != ""
		h.mu.Unlock()
		if k := h.peripheral(); k != nil && (due || locked) {
			h.request(getDevices(*k), 1)
		}
	}
}

func (h *Headset) refresh() {
	for _, m := range []msg{msgModel, msgFirmware, msgBattery, msgCodec, getNoise(0x15), getNoise(0x17), msgEQ} {
		h.request(m, 1)
	}
	h.mu.Lock()
	ask := h.state.table2 != nil && *h.state.table2 && h.state.peripheral == nil && !h.state.NoDeviceList
	h.mu.Unlock()
	if ask {
		h.request(msgT2Support, 1)
		h.waitFor(2*time.Second, func(s *State) bool { return s.peripheral != nil || s.NoDeviceList })
	}
	if k := h.peripheral(); k != nil {
		h.request(getDevices(*k), 1)
		h.request(getPairing(*k), 1)
	}
	h.mu.Lock()
	fixable := h.state.fixable
	h.mu.Unlock()
	if fixable {
		h.request(msgGetAutoSwitch, 1)
	}
}

// ---- framing / ACK handling -----------------------------------------------------------------

func (h *Headset) handle(l io.ReadWriteCloser, p packet) {
	if p.kind == kindAck {
		h.mu.Lock()
		h.seq = p.seq
		h.mu.Unlock()
		poke(h.ack)
		return
	}
	h.write(l, frame(kindAck, 1-p.seq, nil))
	h.mu.Lock()
	was := playingFrom(h.state.Devices)
	h.state.apply(p.kind, p.payload)
	lock, kind, devs := h.lock, h.state.peripheral, h.state.Devices
	now := playingFrom(devs)
	fixable := h.state.fixable
	h.mu.Unlock()
	if fixable {
		go h.syncAutoSwitch() // not inline: the ACKs arrive on this goroutine
	}
	// Only react to playback moving off the locked device, so a failed switch can't loop.
	if lock != "" && was == lock && now != "" && now != lock && kind != nil &&
		slices.ContainsFunc(devs, func(d Device) bool { return d.MAC == lock && d.Connected }) {
		m, _ := switchPlayback(lock)
		go h.do(m, getDevices(*kind)) // not inline: the ACKs arrive on this goroutine
	}
}

// playingFrom returns the MAC of the device the headset is playing from, or "".
func playingFrom(devs []Device) string {
	for _, d := range devs {
		if d.Playing {
			return d.MAC
		}
	}
	return ""
}

func (h *Headset) do(msgs ...msg) error {
	if h.current() == nil {
		return errors.New("headset is not connected")
	}
	for _, m := range msgs {
		if !h.request(m, 1) {
			return errors.New("headset didn't acknowledge the command")
		}
	}
	return nil
}

// request sends one command and waits for its ACK.
func (h *Headset) request(m msg, retries int) bool {
	h.reqMu.Lock()
	defer h.reqMu.Unlock()
	for range retries + 1 {
		h.mu.Lock()
		l, seq, buds := h.link, h.seq, h.buds
		h.want = m.kind
		h.mu.Unlock()
		if l == nil {
			return false
		}
		select {
		case <-h.ack:
		default:
		}
		data := frame(m.kind, seq, m.payload)
		if buds {
			data = budsFrame(m.kind, m.payload)
		}
		h.write(l, data)
		select {
		case <-h.ack:
			if h.current() == l {
				return true
			}
		case <-time.After(1500 * time.Millisecond):
		}
	}
	return false
}

func (h *Headset) write(l io.ReadWriteCloser, data []byte) {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if _, err := l.Write(data); err != nil {
		l.Close()
	}
}

// fail ends the session on l with this error, unless a newer session has replaced it.
func (h *Headset) fail(l io.ReadWriteCloser, text string) {
	h.mu.Lock()
	if h.link == l {
		h.state.Error = text
	}
	h.mu.Unlock()
	l.Close()
}

// ponytail: polls every 20ms instead of a condition variable with timeout; fine for waits of seconds.
func (h *Headset) waitFor(d time.Duration, pred func(*State) bool) bool {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		h.mu.Lock()
		ok := pred(&h.state)
		h.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

func (h *Headset) update(fn func(*State)) {
	h.mu.Lock()
	fn(&h.state)
	h.mu.Unlock()
}

func (h *Headset) current() io.ReadWriteCloser {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.link
}

func (h *Headset) peripheral() *byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state.peripheral
}

func (h *Headset) drop() {
	if l := h.current(); l != nil {
		l.Close()
	}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

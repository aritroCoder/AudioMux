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

// openLink is swapped out by the tests for a fake headset.
var openLink = dial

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
	seq           byte

	reqMu   sync.Mutex // the headset handles one command at a time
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

// setLock holds playback on the device with this MAC: when the headset hands playback to another
// source, it's switched straight back. An empty MAC removes the lock.
func (h *Headset) setLock(mac string) error {
	if mac != "" {
		if err := checkMAC(mac); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.lock = mac
	h.mu.Unlock()
	return nil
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
		l, err := openLink(address)
		local := ""
		if err == nil {
			local = localAddress()
		}
		// Checked and installed under one lock: Disconnect or Connect pressed mid-dial can only
		// drop() a link it can see.
		h.mu.Lock()
		stale := !h.enabled || h.address != address
		if err == nil && !stale {
			h.local, h.link, h.seq, h.state = local, l, 0, State{Status: "connecting"}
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
			reason := h.session(l)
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
		select {
		case <-h.wake:
		case <-time.After(backoff):
		}
	}
}

// session runs a link run() has already installed as h.link.
func (h *Headset) session(l io.ReadWriteCloser) string {
	go h.initialise(l)
	var d deframer
	buf := make([]byte, 4096)
	reason := "Headset closed the connection"
	for {
		n, err := l.Read(buf)
		for _, p := range d.feed(buf[:n]) {
			h.handle(l, p)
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
	if !h.request(msgInit, 3) || !h.waitFor(func(s *State) bool { return s.table2 != nil }) {
		h.mu.Lock()
		if h.link == l { // not a newer session's state
			h.state.Error = "Headset didn't answer the control handshake"
		}
		h.mu.Unlock()
		l.Close()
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
		h.waitFor(func(s *State) bool { return s.peripheral != nil || s.NoDeviceList })
	}
	if k := h.peripheral(); k != nil {
		h.request(getDevices(*k), 1)
		h.request(getPairing(*k), 1)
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
	h.mu.Unlock()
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
		l, seq := h.link, h.seq
		h.mu.Unlock()
		if l == nil {
			return false
		}
		select {
		case <-h.ack:
		default:
		}
		h.write(l, frame(m.kind, seq, m.payload))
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

// ponytail: polls every 20ms instead of a condition variable with timeout; fine for a 2s wait.
func (h *Headset) waitFor(pred func(*State) bool) bool {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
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

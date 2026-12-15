package main

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const keepalive = 30 * time.Second

// Catch silent source changes and reconnects while a lock or block is active.
const lockPoll = time.Second

// Rate-limit rejected requests without delaying a confirmed new connection.
const lockRetry = 2 * time.Second

// While waiting to reconnect, the OS is asked this often whether the headset's link is up.
var linkPoll = 2 * time.Second

// openLink, linkUp and hostAddress are swapped out by the tests for a fake headset.
var openLink, linkUp, hostAddress = dial, osLinkUp, localAddress

var errControlUnavailable = errors.New("Bluetooth is connected, but headset controls are unavailable. Another app may be using them. If this persists, restart the headset.")

const (
	waitingForLink  = "Waiting for the headset to connect to this device in Bluetooth settings. Retry now connects it from here, which may disconnect another device."
	takenOver       = "Another device or app took the headset controls. Retry now takes them back."
	closedByHeadset = "Headset closed the connection"
)

type cmdArgs struct {
	Source  string `json:"source"`
	Action  string `json:"action"`
	Code    string `json:"code"`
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
	Channel string `json:"channel"`
	// Broadcast group edits name the plan version they were based on.
	Group   *broadcastGroup `json:"group,omitempty"`
	Version uint64          `json:"version,omitempty"`
}

// A broadcast group holds playback on the computer that plays its audio.
// Unlike a session lock, it is reapplied after every reconnect.
type groupHold struct {
	ID, Name  string
	Target    string // computer Bluetooth address; "" while unknown
	Exclusive bool   // disconnect other sources, except the controlling computer
}

// Headset keeps the control link up, tracks state, and runs commands.
type Headset struct {
	mu            sync.Mutex
	connectionMu  sync.Mutex // serialize connect, disconnect and blocking a headset
	saveMu        sync.Mutex
	blocks        blocks
	disconnectAt  map[string]time.Time
	state         State
	address       string
	local         string // this computer's Bluetooth address, learned on connect
	lock          string // source device playback is held on; "" = let the headset switch freely
	calls         callOutput
	handsFree     bool
	lockID        string // fresh for each playback lock
	requestID     string // lock requested here via a group member
	groupOutput   groupOutput
	remote        *remoteControl
	hold          groupHold
	held          bool      // lock was set by hold
	connectAt     time.Time // last request for the headset to connect to the hold target
	mediaOnly     bool
	restoreSwitch string // headset whose native fix we must release, including after a link loss
	switchAt      time.Time
	autoReconnect bool
	theme         string // the dashboard's appearance: "" follows the OS, or "light" / "dark"
	showEQ        bool   // Home shows the equalizer; off by default
	enabled       bool
	running       bool // one dial/session loop per controller
	dialRequested bool
	userDial      bool   // the pending dial came from Connect, which may page a headset the OS isn't linked to
	coordinated   bool   // the sync host schedules direct connection attempts
	ticket        string // unique request token, then channelInUse while dialing
	link          io.ReadWriteCloser
	buds          bool // the link speaks the Galaxy Buds protocol; also which service to dial first
	seq           byte
	want          byte // Galaxy Buds: ID of the message whose reply (or ACK) answers the pending request

	reqMu   sync.Mutex // the headset handles one command at a time
	fixMu   sync.Mutex // serializes lock reconciliation and playback switching
	writeMu sync.Mutex
	ack     chan struct{}
	wake    chan struct{}
}

func newHeadset(address string, autoReconnect bool) *Headset {
	return configuredHeadset(config{Address: address, AutoReconnect: &autoReconnect})
}

func configuredHeadset(c config) *Headset {
	return makeController(c, true)
}

func makeController(c config, start bool) *Headset {
	address := strings.ToUpper(c.Address)
	b := c.blocks.normalized()
	h := &Headset{
		blocks:        b,
		handsFree:     runCallOutput != nil && (c.HandsFree == nil || *c.HandsFree),
		state:         State{Status: "disconnected"},
		address:       address,
		autoReconnect: c.AutoReconnect == nil || *c.AutoReconnect,
		showEQ:        c.ShowEQ,
		enabled:       start && address != "" && !slices.Contains(b.Headsets, address),
		ack:           make(chan struct{}, 1), wake: make(chan struct{}, 1),
	}
	h.setTheme(c.Theme)
	if c.Sync != nil {
		_, err := parseSyncCode(c.Sync.Code)
		h.coordinated = err == nil
	}
	if h.enabled {
		h.startLocked()
	}
	return h
}

// ---- public API (called from HTTP handlers) -------------------------------------------------

func (h *Headset) snapshotJSON() ([]byte, error) {
	return h.snapshotWith(nil, nil, syncStatus{}, nil)
}

func (h *Headset) snapshotWith(others map[string]json.RawMessage, playback *playbackState, syncInfo syncStatus, groups *broadcastView) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := h.outputState()
	state, lock, sources := h.state, h.lock, h.blocks.Sources[h.address]
	controller := ""
	if h.link != nil && state.Status == "connected" {
		controller = h.local
	}
	if r := h.remote; r != nil {
		state, lock, sources, controller = r.view.State, r.view.Lock, r.view.Sources, r.view.Controller
	}
	return json.Marshal(struct {
		Sync     syncStatus                 `json:"bluetooth_sync"`
		Groups   *broadcastView             `json:"broadcast,omitempty"`
		Remote   bool                       `json:"remote,omitempty"`
		Playback *playbackState             `json:"playback,omitempty"`
		Other    map[string]json.RawMessage `json:"other_headsets"`
		Calls    callOutput                 `json:"call_output"`
		State
		BlockedHeadsets []string `json:"blocked_headsets,omitempty"`
		BlockedSources  []string `json:"blocked_sources,omitempty"`
		Address         string   `json:"address"`
		Local           string   `json:"local,omitempty"`
		Controller      string   `json:"controller,omitempty"` // holds the control link, when known
		Lock            string   `json:"lock,omitempty"`
		Hold            string   `json:"hold,omitempty"` // name of the broadcast group holding playback
		AutoReconnect   bool     `json:"auto_reconnect"`
		Theme           string   `json:"theme"`
		ShowEQ          bool     `json:"show_eq"`
		Enabled         bool     `json:"enabled"`
	}{syncInfo, groups, h.remote != nil, playback, others, calls, state, h.blocks.Headsets, sources, h.address, h.local, controller, lock, h.hold.Name, h.autoReconnect, h.theme, h.showEQ, h.enabled})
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

// Hold media playback for this session without changing multipoint connections.
// The headset can still prioritize hands-free calls over media.
func (h *Headset) setLock(mac string) error { return h.applyLock(mac, false, rand.Text()) }

func (v groupHold) refuse() error {
	return fmt.Errorf("broadcast subgroup “%s” holds this headset. Deactivate the subgroup to change playback", v.Name)
}

func (h *Headset) holdForGroup(v groupHold) {
	h.mu.Lock()
	changed := h.hold != v
	h.hold = v
	live := changed && h.link != nil
	h.mu.Unlock()
	if live {
		go h.reconcile()
	}
}

func (h *Headset) applyLock(mac string, remote bool, id string) error {
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	h.mu.Lock()
	hold := h.hold
	h.mu.Unlock()
	if hold.ID != "" {
		return hold.refuse()
	}
	var l io.ReadWriteCloser
	if mac != "" {
		if err := checkMAC(mac); err != nil {
			return err
		}
		h.mu.Lock()
		l = h.link
		kind, status := h.state.peripheral, h.state.Status
		h.mu.Unlock()
		if l == nil || kind == nil || status != "connected" {
			return errors.New("start playback on a connected device before locking it")
		}
		if !h.queryState(l, getDevices(*kind), true) {
			return errors.New("could not verify playback before locking")
		}
	}
	h.mu.Lock()
	mac = strings.ToUpper(mac)
	if mac != "" && (h.sourceBlocked(mac) || h.lock != "" && h.lock != mac) {
		h.mu.Unlock()
		return errors.New("unblock this device or release the existing lock first")
	}
	if mac != "" && (!h.enabled || h.state.Status != "connected" || h.link != l ||
		!slices.ContainsFunc(h.state.Devices, func(d Device) bool {
			return strings.EqualFold(d.MAC, mac) && d.Connected && d.Playing
		})) {
		h.mu.Unlock()
		return errors.New("start playback on a connected device before locking it")
	}
	if mac == "" {
		id = ""
	}
	if h.lock != mac || h.lockID != id || h.mediaOnly != remote {
		h.stopCallOutput()
		h.lockID = id
	}
	h.mediaOnly = remote && mac != ""
	h.lock, h.switchAt = mac, time.Time{}
	h.mu.Unlock()
	h.reconcileLocked()
	h.mu.Lock()
	lost := mac != "" && (h.link != l || h.lock != mac)
	if !lost {
		h.startLocalOutput()
	}
	h.mu.Unlock()
	if lost {
		return errors.New("headset disconnected while applying playback lock")
	}
	return nil
}

// Serialize block enforcement and playback recovery with dashboard commands.
func (h *Headset) reconcile() {
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	h.reconcileLocked()
}

// Lock to the hold target while it is connected, otherwise ask the headset
// to connect to it. The controlling computer is never disconnected, since
// that would close the control link. Caller holds fixMu.
func (h *Headset) applyHold(l io.ReadWriteCloser) {
	h.mu.Lock()
	v, k := h.hold, h.state.peripheral
	if v.Target == "" || h.sourceBlocked(v.Target) {
		if h.held {
			h.stopCallOutput()
			h.lock, h.lockID, h.mediaOnly, h.held = "", "", false, false
		}
		h.mu.Unlock()
		return
	}
	if l == nil || h.link != l || k == nil || h.state.Status != "connected" || h.state.Devices == nil {
		h.mu.Unlock()
		return
	}
	connected := slices.ContainsFunc(h.state.Devices, func(d Device) bool { return strings.EqualFold(d.MAC, v.Target) && d.Connected })
	if connected && (h.lock != v.Target || !h.held) {
		h.stopCallOutput()
		h.lock, h.lockID, h.mediaOnly, h.held, h.switchAt = v.Target, rand.Text(), true, true, time.Time{}
	} else if !connected && h.held && h.lock != "" {
		h.lock, h.lockID = "", "" // the group's source changed
	}
	var requests []msg
	now := time.Now()
	if h.disconnectAt == nil {
		h.disconnectAt = make(map[string]time.Time)
	}
	for _, d := range h.state.Devices {
		if v.Exclusive && h.local != "" && d.Connected && !strings.EqualFold(d.MAC, v.Target) && !strings.EqualFold(d.MAC, h.local) &&
			checkMAC(d.MAC) == nil && now.Sub(h.disconnectAt[d.MAC]) >= lockRetry {
			h.disconnectAt[d.MAC] = now
			m, _ := deviceAction(*k, "disconnect", d.MAC)
			requests = append(requests, m)
		}
	}
	if !connected && now.Sub(h.connectAt) >= 5*time.Second &&
		slices.ContainsFunc(h.state.Devices, func(d Device) bool { return strings.EqualFold(d.MAC, v.Target) }) {
		h.connectAt = now
		m, _ := deviceAction(*k, "connect", v.Target)
		requests = append(requests, m)
	}
	h.mu.Unlock()
	for _, m := range requests {
		if !h.requestOn(l, m, 1) {
			return
		}
	}
	if len(requests) > 0 {
		h.queryState(l, getDevices(*k), true)
	}
}

func (h *Headset) reconcileLocked() {
	l := h.current()
	h.applyHold(l)
	h.enforceBlocks(l)
	h.mu.Lock()
	if l == nil || h.link != l {
		h.mu.Unlock()
		return
	}
	m := h.fixMsg()
	h.mu.Unlock()
	if m != nil {
		if !h.requestOn(l, m[0], 1) || !h.queryState(l, msgGetAutoSwitch, false) {
			return
		}
	}
	h.mu.Lock()
	lock, kind := h.lock, h.state.peripheral
	var playback *msg
	if h.link == l && lock != "" && kind != nil && playingFrom(h.state.Devices) != lock &&
		(!h.state.fixable || h.state.AutoSwitch != nil && *h.state.AutoSwitch) &&
		time.Since(h.switchAt) >= lockRetry {
		m, _ := switchPlayback(lock)
		playback, h.switchAt = &m, time.Now()
	}
	h.mu.Unlock()
	if playback != nil {
		h.doOn(l, *playback, getDevices(*kind))
	}
}

// Keep the native fix through an idle pause when the target is the sole source.
// If a competing connection remains, the headset may need auto-switch on briefly
// to let us switch playback back to the target.
// Read-back and rate-limited retries handle rejected settings and changes from other controllers.
// With no lock, only a native fix this process set is restored. Call with h.mu held.
func (h *Headset) fixMsg() []msg {
	s, now := &h.state, playingFrom(h.state.Devices)
	if !s.fixable || s.AutoSwitch == nil {
		return nil
	}
	want := h.lock == "" || now != h.lock
	if h.lock != "" && now == "" && !slices.ContainsFunc(s.Devices, func(d Device) bool {
		return d.Connected && d.MAC != h.lock
	}) {
		want = false
	}
	if h.lock == "" && (h.restoreSwitch == "" || h.restoreSwitch != h.address) {
		return nil
	}
	if *s.AutoSwitch == want {
		if want {
			h.restoreSwitch = ""
		}
		return nil
	}
	if s.autoSwitchWant != nil && *s.autoSwitchWant == want && time.Since(s.autoSwitchAt) < lockRetry {
		return nil
	}
	if !want {
		h.restoreSwitch = h.address
	}
	s.autoSwitchWant, s.autoSwitchAt = &want, time.Now()
	return []msg{setAutoSwitch(want), msgGetAutoSwitch}
}

// connect controls the headset once the OS is linked to it.
func (h *Headset) connect(address string) error { return h.connectWith(address, false) }

// connectNow is the dashboard's Connect. It may page the headset and take it from another device.
func (h *Headset) connectNow(address string) error { return h.connectWith(address, true) }

func (h *Headset) connectWith(address string, user bool) error {
	if err := checkMAC(address); err != nil {
		return err
	}
	address = strings.ToUpper(address)
	h.connectionMu.Lock()
	defer h.connectionMu.Unlock()
	h.mu.Lock()
	blocked := slices.Contains(h.blocks.Headsets, address)
	already := h.enabled && h.address == address && (h.remote != nil || h.link != nil || h.state.Status == "connecting")
	h.mu.Unlock()
	if already && !blocked {
		return nil
	}
	if blocked {
		return errors.New("unblock this headset before connecting")
	}
	h.disconnectLocked()
	h.mu.Lock()
	if h.address != address {
		h.state = State{Status: "disconnected"}
		h.local = ""
	}
	h.address, h.enabled, h.userDial = address, true, user
	h.startLocked()
	h.mu.Unlock()
	return nil
}

func (h *Headset) disconnect() {
	h.connectionMu.Lock()
	defer h.connectionMu.Unlock()
	h.disconnectLocked()
}

func (h *Headset) disconnectLocked() {
	h.mu.Lock()
	h.requestID = ""
	h.stopCallOutput()
	h.remote = nil
	h.ticket = ""
	h.enabled, h.lock, h.held = false, "", false
	if h.running {
		poke(h.wake)
	}
	h.mu.Unlock()
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	h.mu.Lock()
	l := h.link
	ours := h.restoreSwitch != "" && h.restoreSwitch == h.address
	h.mu.Unlock()
	if l != nil && ours {
		// Shutdown cannot wait for another poll. Ignore the normal cooldown for the first
		// restore, then allow two spaced retries if the headset ACKs but rejects it.
		for attempt := 0; attempt < 3; attempt++ {
			if !h.requestOn(l, setAutoSwitch(true), 1) || !h.queryState(l, msgGetAutoSwitch, false) {
				break
			}
			h.mu.Lock()
			restored := h.link == l && h.state.AutoSwitch != nil && *h.state.AutoSwitch
			if restored {
				h.restoreSwitch = ""
			}
			h.mu.Unlock()
			if restored || h.current() != l {
				break
			}
			if attempt < 2 {
				time.Sleep(lockRetry)
			}
		}
	}
	h.drop()
}

func (h *Headset) setAutoReconnect(on bool) {
	h.mu.Lock()
	h.autoReconnect = on
	if on && h.enabled && !h.running {
		h.startLocked()
	} else if !on && h.running {
		poke(h.wake)
	}
	h.mu.Unlock()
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
		if !h.refreshOn(h.current()) {
			return errors.New("headset did not report fresh state")
		}
		return nil
	}
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	a.MAC = strings.ToUpper(a.MAC)
	h.mu.Lock()
	kind, lock, l, hold := h.state.peripheral, h.lock, h.link, h.hold
	blocked := h.sourceBlocked(a.MAC)
	h.mu.Unlock()
	if kind == nil {
		return errors.New("this headset doesn't expose device management")
	}
	if hold.ID != "" && (a.Action == "play_here" || a.Action == "device" && a.Op != "connect" && strings.EqualFold(a.MAC, hold.Target)) {
		return hold.refuse()
	}
	switch a.Action {
	case "device":
		if a.Op == "connect" && blocked {
			return errors.New("unblock the device before connecting")
		}
		if lock != "" && lock == a.MAC && a.Op != "connect" {
			return errors.New("unlock this device first")
		}
		m, err = deviceAction(*kind, a.Op, a.MAC)
	case "play_here":
		if blocked || lock != "" && lock != a.MAC {
			return errors.New("unblock the device or release the playback lock first")
		}
		m, err = switchPlayback(a.MAC)
	case "pairing_mode":
		return h.doOn(l, setPairing(*kind, a.On), getPairing(*kind))
	default:
		return errors.New("unknown action")
	}
	if err != nil {
		return err
	}
	return h.doOn(l, m, getDevices(*kind))
}

// ---- connection loop ------------------------------------------------------------------------

// Call with mu held or before publishing a new controller. A Connect
// during backoff or teardown asks the existing loop for one immediate dial.
func (h *Headset) startLocked() {
	h.dialRequested = true
	if h.running {
		poke(h.wake)
		return
	}
	h.running = true
	go h.run()
}

func (h *Headset) run() {
	backoff := 2 * time.Second
	for {
		h.mu.Lock()
		address := h.address
		if !h.enabled || h.remote != nil || address == "" || (!h.dialRequested && !h.autoReconnect) {
			if h.ticket != "" {
				h.state.Status = "disconnected"
			}
			h.ticket = ""
			h.running = false
			h.mu.Unlock()
			return
		}
		if !h.userDial {
			h.mu.Unlock()
			if !linkUp(address) {
				h.awaitLink(address)
				continue
			}
			h.mu.Lock()
			if !h.enabled || h.remote != nil || h.address != address {
				h.mu.Unlock()
				continue
			}
		}
		select {
		case <-h.wake:
		default:
		}
		h.state.Status, h.state.Error = "connecting", ""
		if h.coordinated && h.ticket != channelInUse {
			if h.ticket == "" {
				h.ticket = rand.Text()
			}
			h.mu.Unlock()
			<-h.wake // grant, a shared connection, disconnect, or leaving sync
			continue
		}
		h.ticket, h.dialRequested, h.userDial = channelInUse, false, false
		h.mu.Unlock()
		l, buds, err := h.dial(address)
		local := ""
		if err == nil {
			local = hostAddress()
		}
		// Checked and installed under one lock: Disconnect or Connect pressed mid-dial can only
		// drop() a link it can see.
		h.mu.Lock()
		h.ticket = ""
		stale := !h.enabled || h.remote != nil || h.address != address
		if stale {
			h.state.Status = "disconnected"
		} else if err != nil {
			h.state.Status = "disconnected"
			// Keep growing past the link's idle timeout, including after a refusal:
			// frequent dials would hold the OS link up by themselves and defeat the link gate.
			backoff = min(backoff*2, time.Minute)
			if errors.Is(err, errControlUnavailable) {
				h.state.Error = err.Error()
			} else {
				h.state.Error = "Could not reach headset: " + err.Error()
			}
		} else {
			h.disconnectAt = nil
			h.local, h.link, h.seq, h.buds, h.state = local, l, 0, buds, State{Kind: "sony", Status: "connecting"}
			if buds {
				h.state.Kind, h.state.NoDeviceList = "galaxy", true
			}
		}
		h.mu.Unlock()
		if stale {
			if l != nil {
				l.Close()
			}
			continue
		}
		taken := false
		if err == nil {
			backoff = 2 * time.Second
			reason := h.session(l, buds)
			h.mu.Lock()
			h.state.Status = "disconnected"
			if !h.enabled {
				h.state.Error = ""
			} else if h.state.Error == "" {
				h.state.Error = reason
				taken = reason == closedByHeadset
			}
			h.mu.Unlock()
		}
		h.mu.Lock()
		retry := h.enabled && h.remote == nil && h.autoReconnect && !h.dialRequested
		h.mu.Unlock()
		if retry && taken && linkUp(address) {
			h.yield(address)
		} else if retry {
			h.wait(backoff, address)
		}
	}
}

// yield leaves the controls to the device that took them until Connect is pressed or the OS link
// drops. The headset gives its single control channel to the newest opener, so two controllers
// that retry would take it from each other forever, and that churn jams it for every device.
func (h *Headset) yield(address string) {
	h.mu.Lock()
	if h.enabled && h.remote == nil && h.address == address {
		h.state.Error = takenOver
	}
	h.mu.Unlock()
	t := time.NewTicker(linkPoll)
	defer t.Stop()
	for {
		select {
		case <-h.wake:
			return
		case <-t.C:
			if !linkUp(address) {
				return
			}
		}
	}
}

// awaitLink holds automatic dials until the OS links to the headset or Connect is pressed. Paging
// a headset whose two multipoint slots are taken makes it drop a device, and repeated takeovers
// jam its control channel for every device until it restarts.
func (h *Headset) awaitLink(address string) {
	h.mu.Lock()
	if h.enabled && h.remote == nil && h.address == address {
		h.ticket = "" // give up any group turn: there is nothing to dial
		h.state.Status, h.state.Error = "disconnected", waitingForLink
	}
	h.mu.Unlock()
	t := time.NewTicker(linkPoll)
	defer t.Stop()
	for {
		select {
		case <-h.wake:
			return
		case <-t.C:
			if linkUp(address) {
				return
			}
		}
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

// Probe both services only until we know which one this headset uses.
func (h *Headset) dial(address string) (io.ReadWriteCloser, bool, error) {
	h.mu.Lock()
	buds := h.buds
	known := h.state.Kind != ""
	enabled := h.enabled && h.remote == nil && h.address == address
	h.mu.Unlock()
	if !enabled {
		return nil, buds, errors.New("connection cancelled")
	}
	uuids := map[bool][16]byte{false: serviceUUID, true: budsUUID}
	l, err := openLink(address, uuids[buds])
	if err == nil || known {
		return l, buds, err
	}
	h.mu.Lock()
	stale := !h.enabled || h.remote != nil || h.address != address
	h.mu.Unlock()
	if stale {
		return nil, buds, err
	}
	if l, err2 := openLink(address, uuids[!buds]); err2 == nil {
		return l, !buds, nil
	} else if errors.Is(err2, errControlUnavailable) {
		return nil, !buds, err2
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
	reason := closedByHeadset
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
	if h.link == l {
		h.requestID = ""
		h.stopCallOutput()
		h.link, h.lock, h.held = nil, "", false
		h.state.Status = "disconnected"
		h.state.Devices, h.state.AutoSwitch = nil, nil
	}
	h.mu.Unlock()
	poke(h.ack)
	l.Close()
	return reason
}

func (h *Headset) initialise(l io.ReadWriteCloser) {
	// Headsets sometimes ignore the first init, hence the retries.
	if !h.requestOn(l, msgInit, 3) || !h.waitFor(2*time.Second, func(s *State) bool { return s.table2 != nil }) {
		h.fail(l, "Headset didn't answer the control handshake")
		return
	}
	if !h.refreshOn(l) {
		h.fail(l, "Headset did not report its initial state")
		return
	}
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
		if due && !h.requestOn(l, msgBattery, 1) {
			h.fail(l, "Headset stopped answering; reconnecting") // instead of showing stale data
			return
		}
		h.mu.Lock()
		locked := h.lock != "" || h.restoreSwitch != "" && h.restoreSwitch == h.address
		guarded := locked || h.hold.Target != "" || h.held || len(h.blocks.Sources[h.address]) > 0
		fixable := h.state.fixable
		h.mu.Unlock()
		if k := h.peripheral(); k != nil && (due || guarded) {
			if !h.queryState(l, getDevices(*k), true) {
				return
			}
			if fixable && (due || locked && n%3 == 0) {
				if !h.queryState(l, msgGetAutoSwitch, false) {
					return
				}
			}
			h.reconcile()
		}
	}
}

func (h *Headset) refreshOn(l io.ReadWriteCloser) bool {
	for _, m := range []msg{msgModel, msgFirmware, msgBattery, msgCodec, getNoise(0x15), getNoise(0x17), msgEQ} {
		if !h.requestOn(l, m, 1) {
			return false
		}
	}
	h.mu.Lock()
	ask := h.state.table2 != nil && *h.state.table2 && h.state.peripheral == nil && !h.state.NoDeviceList
	h.mu.Unlock()
	if ask {
		h.requestOn(l, msgT2Support, 1)
		h.waitFor(2*time.Second, func(s *State) bool { return s.peripheral != nil || s.NoDeviceList })
	}
	if k := h.peripheral(); k != nil {
		if !h.queryState(l, getDevices(*k), true) {
			return false
		}
		h.requestOn(l, getPairing(*k), 1)
	}
	h.mu.Lock()
	fixable := h.state.fixable
	h.mu.Unlock()
	if fixable {
		return h.queryState(l, msgGetAutoSwitch, false)
	}
	return h.current() == l
}

// An ACK only confirms receipt. Require a fresh state reply before trusting a lock or a poll.
func (h *Headset) queryState(l io.ReadWriteCloser, m msg, devices bool) bool {
	version := func(s *State) uint64 {
		if devices {
			return s.devicesVersion
		}
		return s.switchVersion
	}
	h.mu.Lock()
	before := version(&h.state)
	h.mu.Unlock()
	if h.requestOn(l, m, 1) && h.waitFor(2*time.Second, func(s *State) bool {
		return h.link != l || version(s) != before
	}) && h.current() == l {
		return true
	}
	h.fail(l, "Headset stopped reporting playback state; reconnecting")
	return false
}

// ---- framing / ACK handling -----------------------------------------------------------------

func (h *Headset) handle(l io.ReadWriteCloser, p packet) {
	h.mu.Lock()
	current := h.link == l
	h.mu.Unlock()
	if !current {
		return
	}
	if p.kind == kindAck {
		h.mu.Lock()
		h.seq = p.seq
		h.mu.Unlock()
		poke(h.ack)
		return
	}
	h.write(l, frame(kindAck, 1-p.seq, nil))
	h.mu.Lock()
	if h.link != l {
		h.mu.Unlock()
		return
	}
	version, switchVersion := h.state.devicesVersion, h.state.switchVersion
	h.state.apply(p.kind, p.payload)
	devicesChanged := version != h.state.devicesVersion
	if devicesChanged {
		for mac := range h.disconnectAt {
			if !slices.ContainsFunc(h.state.Devices, func(d Device) bool { return d.Connected && d.MAC == mac }) {
				delete(h.disconnectAt, mac)
			}
		}
	}
	if h.lock != "" && h.state.Devices != nil &&
		!slices.ContainsFunc(h.state.Devices, func(d Device) bool {
			return strings.EqualFold(d.MAC, h.lock) && d.Connected
		}) {
		h.stopCallOutput()
		if !h.held {
			h.state.notice("Playback lock released: the device disconnected")
		}
		h.lock = "" // a group hold locks again when the target reconnects
	}
	reconcile := (devicesChanged || switchVersion != h.state.switchVersion ||
		p.kind == kindCmd2 && len(p.payload) >= 2 && p.payload[0] == 0x3D && p.payload[1] == 1) &&
		(h.lock != "" || h.restoreSwitch != "" || h.hold.Target != "" || len(h.blocks.Sources[h.address]) > 0)
	h.mu.Unlock()
	if reconcile {
		go h.reconcile() // not inline: the ACKs arrive on this goroutine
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
	return h.doOn(h.current(), msgs...)
}

func (h *Headset) doOn(l io.ReadWriteCloser, msgs ...msg) error {
	if l == nil || h.current() != l {
		return errors.New("headset is not connected")
	}
	for _, m := range msgs {
		if !h.requestOn(l, m, 1) {
			return errors.New("headset didn't acknowledge the command")
		}
	}
	return nil
}

// request sends one command and waits for its ACK.
func (h *Headset) request(m msg, retries int) bool {
	return h.requestOn(h.current(), m, retries)
}

// Bind queued requests to their original session so an old recovery cannot control a new link.
func (h *Headset) requestOn(l io.ReadWriteCloser, m msg, retries int) bool {
	h.reqMu.Lock()
	defer h.reqMu.Unlock()
	for range retries + 1 {
		h.mu.Lock()
		current, seq, buds := h.link, h.seq, h.buds
		h.want = m.kind
		h.mu.Unlock()
		if l == nil || current != l {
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
		h.fail(l, "Connection lost: "+err.Error())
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
	h.mu.Lock()
	l := h.link
	h.link = nil
	h.stopCallOutput()
	h.lock, h.held = "", false
	h.state.Status, h.state.Error = "disconnected", ""
	h.state.Devices, h.state.AutoSwitch = nil, nil
	h.mu.Unlock()
	if l != nil {
		l.Close()
	}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

package main

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	errSyncLost        = errors.New("Bluetooth sync interrupted. Check the headset before retrying")
	errControlMoved    = errors.New("The computer controlling this headset changed or lost its link. Try again in a moment")
	errSyncUnavailable = errors.New("command unavailable over Bluetooth sync") // older builds send this exact text
)

type syncConfig struct {
	Host bool   `json:"host"`
	Code string `json:"code"`
	// Learned from the computer that created the group, so another desktop
	// can stand in for it while it is offline.
	Hosts []string       `json:"hosts,omitempty"` // the other desktops' Bluetooth addresses
	Plan  *broadcastPlan `json:"plan,omitempty"`
}

type syncStatus struct {
	CanHost bool   `json:"can_host"`
	Mode    string `json:"mode,omitempty"`
	Code    string `json:"code,omitempty"`
	StandIn bool   `json:"stand_in,omitempty"`
	Count   int    `json:"count"`
	Common  int    `json:"common"`
	Problem string `json:"problem,omitempty"`
}

// A group has one desktop listening for connections. The device that
// actually holds each headset's control link can be any member.
type syncGroup struct {
	ctx                  context.Context
	cancel               context.CancelFunc
	owner                *headsetGroup
	host                 bool
	standIn              bool // hosting while the computer that created the group is offline
	code, address, local string
	mu                   sync.Mutex
	peers                []*syncPeer
	problem              string
	common               int
	hosts                []string             // stand-in order after the group's own host
	upstream             string               // the host this member is linked to
	joined               time.Time            // when this member last had a host
	relays               map[string]*syncPeer // elected controllers, protected by owner.edit
	started              time.Time
	turns                map[string]dialTurn      // outstanding grants, protected by owner.edit
	listeners            map[*syncPeer]*groupFeed // our group's audio over Bluetooth, protected by owner.edit
}

const standInNotice = "The group host is offline. Broadcast subgroups can be edited when it's back."

var (
	dialGroup, listenGroup = dial, listenSync
	// How long a desktop waits for every computer ranked above it before
	// hosting, and how often a stand-in checks whether one of them is back.
	failoverAfter, probeEvery = 30 * time.Second, 20 * time.Second
	syncRoutines              sync.WaitGroup // lets tests restore these after every group has stopped
)

type groupFeed struct {
	group string
	sub   *audioSub
}

type sharedState struct {
	State
	Lock    string   `json:"lock,omitempty"`
	LockID  string   `json:"lock_id,omitempty"`
	Sources []string `json:"sources,omitempty"`
	// The controlling computer's Bluetooth address. Android can't read its own.
	Controller string `json:"controller,omitempty"`
}

type remoteControl struct {
	via  *syncPeer
	view *sharedState
}

// A nil value advertises an enabled headset without claiming control.
func validInventory(devices map[string]*sharedState) bool {
	if len(devices) > 64 {
		return false
	}
	for id, d := range devices {
		if len(id) != 32 {
			return false
		}
		if _, err := hex.DecodeString(id); err != nil {
			return false
		}
		if d == nil {
			continue
		}
		if len(d.LockID) > 64 || d.Status != "connected" || (d.Kind != "sony" && d.Kind != "galaxy") || (d.Lock != "" && checkMAC(d.Lock) != nil) || (d.Controller != "" && checkMAC(d.Controller) != nil) || len(d.Sources) > 64 || len(d.Devices) > 64 || (d.EQ != nil && len(d.EQ.Bands) > 5) {
			return false
		}
		for _, mac := range d.Sources {
			if checkMAC(mac) != nil || strings.ToUpper(mac) != mac {
				return false
			}
		}
		for _, v := range d.Devices {
			if checkMAC(v.MAC) != nil {
				return false
			}
		}
	}
	return true
}

var groupEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func newSyncCode(addr string) string {
	var key [16]byte
	rand.Read(key[:])
	return strings.ReplaceAll(addr, ":", "") + "-" + groupEncoding.EncodeToString(key[:])
}

func parseSyncCode(code string) (string, error) {
	prefix, token, _ := strings.Cut(code, "-")
	key, err := groupEncoding.DecodeString(token)
	if len(prefix) == 12 && err == nil && len(key) == 16 && groupEncoding.EncodeToString(key) == token {
		addr := prefix[:2] + ":" + prefix[2:4] + ":" + prefix[4:6] + ":" + prefix[6:8] + ":" + prefix[8:10] + ":" + prefix[10:]
		if checkMAC(addr) == nil {
			return addr, nil
		}
	}
	return "", errors.New("enter the full Bluetooth group code")
}

// Caller holds g.mu for reading.
func (g *headsetGroup) syncStatus() syncStatus {
	v := syncStatus{CanHost: runtime.GOOS != "android"}
	if s := g.syncing; s != nil {
		self := g.groupSelf().ID
		s.mu.Lock()
		defer s.mu.Unlock()
		v.Mode, v.StandIn = "join", s.standIn
		if s.host && !s.standIn {
			v.Mode = "host"
			v.Code = s.code
		}
		v.Count, v.Common, v.Problem = s.others(self), s.common, cmp.Or(s.problem, s.outdated())
	}
	return v
}

// The other members in the group. A member links only to the host, which
// lists everyone it reaches. Caller holds s.mu.
func (s *syncGroup) others(self string) int {
	n := len(s.peers)
	for _, p := range s.peers {
		listed := 0
		for _, m := range p.members {
			if m.ID != self {
				listed++
			}
		}
		if p.ctx.Err() == nil {
			n = max(n, listed)
		}
	}
	return n
}

// Caller holds s.mu.
func (s *syncGroup) outdated() string {
	var older []string
	for _, p := range s.peers {
		if p.ctx.Err() != nil || !p.received {
			continue
		}
		if p.protocol > syncProtocol {
			return "Update AudioMux on this computer: " + p.name() + " runs a newer version."
		}
		if p.protocol < syncProtocol {
			older = append(older, p.name())
		}
	}
	if len(older) == 0 {
		return ""
	}
	return "Update AudioMux on " + strings.Join(older, ", ") + ": older versions can't use every group feature."
}

// All lifecycle changes and controller handoffs are serialized with
// Connect, Disconnect and Block. Nothing waits for a peer under g.edit.
func (g *headsetGroup) configureSync(a cmdArgs) error {
	if a.Op == "stop" {
		if g.cfg.Sync != nil && !g.cfg.Sync.Host {
			g.keepOwnGroups()
		}
		g.stopSync()
		g.cfg.Sync = nil
		return writeConfig(g.cfg)
	}
	if g.syncing != nil {
		return errors.New("leave the current Bluetooth group first")
	}
	c := &syncConfig{Host: a.Op == "host", Code: strings.ToUpper(strings.TrimSpace(a.Code))}
	if c.Host {
		if runtime.GOOS == "android" {
			return errors.New("create the group on a desktop")
		}
		addr := hostAddress()
		if checkMAC(addr) != nil {
			return errors.New("turn on Bluetooth to create a group")
		}
		c.Code = newSyncCode(addr)
	} else if a.Op != "join" {
		return errors.New("unknown sync action")
	}
	addr, err := parseSyncCode(c.Code)
	if err != nil {
		return err
	}
	if !c.Host && addr == hostAddress() {
		return errors.New("enter a code from another computer")
	}
	cfg := g.cfg
	cfg.Sync = c
	if err := writeConfig(cfg); err != nil {
		return err
	}
	g.cfg = cfg
	g.startSync()
	return nil
}

func (g *headsetGroup) startSync() {
	c := g.cfg.Sync
	if c == nil || g.syncing != nil || g.closed {
		return
	}
	addr, err := parseSyncCode(c.Code)
	if err != nil {
		return
	}
	for _, h := range g.all() {
		h.mu.Lock()
		h.coordinated = true
		h.mu.Unlock()
	}
	g.launchSync(addr, c.Code, c.Host, false, c.Hosts)
}

// Caller holds g.edit.
func (g *headsetGroup) launchSync(address, code string, host, standIn bool, hosts []string) {
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	s := &syncGroup{owner: g, host: host, standIn: standIn, address: address, code: code, hosts: hosts,
		ctx: ctx, cancel: cancel, started: now, joined: now}
	g.mu.Lock()
	g.syncing = s
	g.mu.Unlock()
	syncRoutines.Go(s.run)
	syncRoutines.Go(s.connect)
}

// Restart the group as a stand-in host, or as a member again, without
// releasing the headsets it coordinates.
func (g *headsetGroup) switchRole(old *syncGroup, standIn bool) {
	g.edit.Lock()
	defer g.edit.Unlock()
	if g.syncing != old || g.closed || old.ctx.Err() != nil {
		return
	}
	old.cancel()
	old.feed(nil, "")
	old.mu.Lock()
	hosts := old.hosts
	old.mu.Unlock()
	g.launchSync(old.address, old.code, standIn, standIn, hosts)
}

// The computer that created the group hosts it. While it is offline, the
// first reachable desktop in Bluetooth address order stands in. A desktop
// dials only the computers ranked above it. Android dials every one.
func (s *syncGroup) ranked(self string) (above []string, standIn bool) {
	s.mu.Lock()
	order := append([]string{s.address}, s.hosts...)
	s.mu.Unlock()
	if i := slices.Index(order, self); i >= 0 {
		return order[:i], i > 0
	}
	return order, false
}

func standIns(members []groupMember, known []string, host string) []string {
	hosts := slices.Clone(known)
	for _, m := range members {
		addr := strings.ToUpper(m.Address)
		if m.Platform != "android" && validMAC(addr) && addr != host && !slices.Contains(hosts, addr) {
			hosts = append(hosts, addr)
		}
	}
	slices.Sort(hosts)
	return hosts
}

func (s *syncGroup) join(self string) error {
	above, standIn := s.ranked(self)
	var first error
	for _, addr := range above {
		if s.ctx.Err() != nil {
			return nil
		}
		raw, err := dialGroup(addr, syncUUID)
		if err == nil {
			s.mu.Lock()
			s.upstream = addr
			s.mu.Unlock()
			err = s.serve(raw)
			s.mu.Lock()
			s.upstream = ""
			if !errors.Is(err, errSyncAuth) {
				s.joined = time.Now()
			}
			s.mu.Unlock()
			if !errors.Is(err, errSyncAuth) {
				return err
			}
		}
		first = cmp.Or(first, err)
	}
	s.mu.Lock()
	idle := time.Since(s.joined)
	s.mu.Unlock()
	if standIn && idle >= failoverAfter {
		s.owner.switchRole(s, true)
		return nil
	}
	return fmt.Errorf("could not reach the group over Bluetooth. Check pairing and range (%w)", first)
}

// A stand-in steps down as soon as a computer ranked above it hosts this group again.
func (s *syncGroup) probe() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(probeEvery):
		}
		above, _ := s.ranked(strings.ToUpper(hostAddress()))
		for _, addr := range above {
			if s.ctx.Err() != nil {
				return
			}
			raw, err := dialGroup(addr, syncUUID)
			if err != nil {
				continue
			}
			ctx, cancel := context.WithTimeout(s.ctx, syncTimeout)
			_, err = s.handshake(ctx, raw, false)
			cancel()
			raw.Close()
			if err == nil {
				s.owner.switchRole(s, false)
				return
			}
		}
	}
}

func (g *headsetGroup) stopSync() {
	g.mu.Lock()
	s := g.syncing
	g.syncing = nil
	g.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	s.feed(nil, "")
	g.stopStreams()
	// Before turns end, or a follower could take the controls from their holder.
	for addr := range g.groups.mirrors {
		g.releaseAuto(addr)
	}
	for _, h := range g.all() {
		h.mu.Lock()
		h.coordinated = false
		if h.groupOutput.approval != "" {
			h.stopCallOutput()
		}
		h.groupOutput.remoteStatus = ""
		if h.ticket != "" {
			poke(h.wake)
		}
		h.mu.Unlock()
		h.follow(nil, "", !g.closed)
	}
}

func (s *syncGroup) remove(p *syncPeer) {
	p.cancel()
	s.mu.Lock()
	s.peers = slices.DeleteFunc(s.peers, func(other *syncPeer) bool { return other == p })
	s.mu.Unlock()
}

func (s *syncGroup) connect() {
	slots := make(chan struct{}, 8)
	accept := func(raw io.ReadWriteCloser) {
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); s.serve(raw) }()
		default:
			raw.Close()
		}
	}
	if s.standIn {
		syncRoutines.Go(s.probe)
	}
	for s.ctx.Err() == nil {
		var err error
		self := strings.ToUpper(hostAddress())
		switch {
		case s.host && !s.standIn && self != s.address:
			err = errors.New("turn on the original Bluetooth adapter or create a new group")
		case s.host:
			s.mu.Lock()
			s.problem = ""
			s.mu.Unlock()
			err = listenGroup(s.ctx, accept)
		default:
			err = s.join(self)
		}
		if err != nil {
			s.mu.Lock()
			s.problem = err.Error()
			s.mu.Unlock()
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *syncGroup) run() {
	s.local = hostAddress()
	tick := time.NewTicker(450 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
			s.reconcile()
		}
	}
}

// Reserve the channel while opening it or waiting for the initial handshake.
// No headset details are needed to tell the host that it is already in use.
const channelInUse = "active"

func (h *Headset) inventory() (string, *sharedState, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.enabled || h.address == "" {
		return "", nil, ""
	}
	if h.remote != nil {
		return h.address, nil, ""
	}
	if h.link != nil && h.state.Status != "connected" {
		return h.address, nil, channelInUse
	}
	if h.link == nil {
		return h.address, nil, h.ticket
	}
	// Notifications can edit device flags and Buds noise levels in place.
	v := h.state
	v.Devices = slices.Clone(v.Devices)
	if v.Noise != nil {
		v.Noise = new(*v.Noise)
	}
	s := &sharedState{State: v, Lock: h.lock, LockID: h.lockID, Sources: slices.Clone(h.blocks.Sources[h.address])}
	if checkMAC(h.local) == nil {
		s.Controller = strings.ToUpper(h.local)
	}
	return h.address, s, channelInUse
}

func (h *Headset) grant(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if token != "" && token == h.ticket && h.enabled && h.remote == nil {
		h.ticket = channelInUse
		poke(h.wake)
	}
}

// Following another member, or holding or opening the control link.
func (h *Headset) engaged() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.remote != nil || h.link != nil || h.ticket == channelInUse
}

// Compare group-specific IDs before sending details. A headset unique to
// one member never needs to disclose its address or paired device list.
func (s *syncGroup) id(addr string) string {
	m := hmac.New(sha256.New, []byte(s.code))
	m.Write([]byte("headset/" + addr))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

type syncMatch struct {
	local    *Headset
	address  string
	direct   *sharedState
	members  []*syncPeer
	remote   *remoteControl
	token    string
	requests []dialTurn
	busy     bool
	signals  []lockSignal
	stale    bool
}

type dialTurn struct {
	peer  *syncPeer // nil for the host
	token string
}

func (m *syncMatch) request(p *syncPeer, token string) {
	if token == channelInUse {
		m.busy = true
	} else if token != "" {
		m.requests = append(m.requests, dialTurn{p, token})
	}
}

// The desktop resolves ties in favor of its direct link, then the earliest
// connected member. A client only advertises a direct link. Mirrored state
// never counts as ownership, including when the host only relays a headset.
func (s *syncGroup) reconcile() {
	g := s.owner
	g.edit.Lock()
	defer g.edit.Unlock()
	if g.syncing != s || s.ctx.Err() != nil {
		return
	}
	matches := make(map[string]*syncMatch)
	for _, h := range g.all() {
		addr, direct, token := h.inventory()
		if addr != "" {
			m := &syncMatch{local: h, address: addr, direct: direct, token: token}
			m.request(nil, token)
			matches[s.id(addr)] = m
		}
	}
	self := g.groupSelf()
	var plan *broadcastPlan
	if s.host {
		plan = &broadcastPlan{}
		if s.standIn {
			if g.cfg.Sync != nil && g.cfg.Sync.Plan != nil {
				plan = g.cfg.Sync.Plan
			}
		} else if g.cfg.Broadcast != nil {
			plan = g.cfg.Broadcast
		}
	}
	var learned *syncConfig
	outgoing := make(map[*syncPeer]syncFrame)
	listen, serving := g.bluetoothListens(), g.servingGroup()
	var feeds []*syncPeer
	s.mu.Lock()
	if s.host {
		for _, p := range s.peers {
			if p.ctx.Err() == nil && p.hears {
				for _, id := range p.listen {
					if !slices.Contains(listen, id) {
						listen = append(listen, id)
					}
				}
			}
		}
	}
	var members []groupMember
	if s.host && self.ID != "" {
		members = append(members, self)
		for _, p := range s.peers {
			if p.ctx.Err() == nil && p.member != nil && len(members) < maxMembers &&
				!slices.ContainsFunc(members, func(m groupMember) bool { return m.ID == p.member.ID }) {
				members = append(members, *p.member)
			}
		}
	}
	for _, p := range s.peers {
		if p.ctx.Err() != nil {
			continue
		}
		out := make(map[string]*sharedState)
		turns := make(map[string]string)
		frame := syncFrame{Inventory: true, Devices: out, Locks: make(map[string]lockSignal), Coordinated: true, Turns: turns, Audio: 1, Listen: listen, Protocol: syncProtocol}
		if serving != "" && p.hears && slices.Contains(p.listen, serving) {
			feeds = append(feeds, p)
		}
		if s.host {
			frame.Members, frame.Plan = members, plan
		} else if self.ID != "" {
			frame.Member = &self
		}
		outgoing[p] = frame
		if c := g.cfg.Sync; !s.host && c != nil && s.upstream == s.address && p.plan != nil {
			// Keep desktops that are away now, or two of them could stand in without knowing each other.
			hosts := standIns(p.members, c.Hosts, s.address)
			if !slices.Equal(hosts, c.Hosts) || c.Plan == nil || c.Plan.Version != p.plan.Version {
				next, saved := *c, p.plan.clone()
				next.Hosts, next.Plan = hosts, &saved
				learned = &next
				s.hosts = hosts
			}
		}
		if !s.host {
			// Offer our IDs. The host replies only for matches.
			for id, m := range matches {
				out[id] = nil
				if m.token != "" {
					turns[id] = m.token
				}
				// An older host still shares established sessions.
				if !p.received || p.coordinated && p.turns[id] != m.token {
					m.busy = true
				}
			}
		}
		for id, view := range p.devices {
			m := matches[id]
			if m == nil {
				if !s.host {
					continue
				}
				m = &syncMatch{}
				matches[id] = m
			}
			m.members = append(m.members, p)
			fresh := time.Since(p.refreshed) < groupOutputTimeout/2
			if signal, ok := p.locks[id]; fresh && ok {
				m.signals = append(m.signals, signal)
			}
			if s.host {
				m.request(p, p.turns[id])
			}
			if view != nil && m.remote == nil && (!s.host || m.direct == nil) {
				m.remote = &remoteControl{via: p, view: view}
				m.stale = !fresh || p.locks[id].ID != view.LockID
			}
		}
	}
	s.mu.Unlock()
	s.feed(feeds, serving)
	s.relays = make(map[string]*syncPeer)
	next := make(map[string]dialTurn)
	common := 0
	changed := false
	for id, m := range matches {
		// Keep an outstanding grant until its request disappears. An
		// arriving host request must not preempt a client mid-connect.
		// If the host is unreachable, resume independent control after
		// a short startup window for the Bluetooth sync handshake.
		standalone := len(outgoing) == 0 && time.Since(s.started) >= 3*time.Second
		if !m.busy && m.remote == nil && m.direct == nil && len(m.requests) > 0 &&
			(s.host || len(outgoing) > 0 || standalone) {
			turn := s.turns[id]
			if !slices.Contains(m.requests, turn) {
				turn = m.requests[0]
			}
			next[id] = turn
			if turn.peer == nil {
				m.local.grant(turn.token)
			} else {
				outgoing[turn.peer].Turns[id] = turn.token
			}
		}
		if m.local != nil {
			m.local.follow(m.remote, s.local, true)
			if m.remote != nil && !slices.Equal(g.cfg.Sources[m.address], m.remote.view.Sources) {
				// Carry the controlling headset's source policy into a local takeover.
				g.cfg.replaceSources(m.address, m.remote.view.Sources)
				m.local.mu.Lock()
				m.local.blocks.replaceSources(m.address, m.remote.view.Sources)
				m.local.mu.Unlock()
				changed = true
			}
		}
		signal := m.lockSignal(s.host)
		if len(m.members) == 0 || (m.local == nil && len(m.members) < 2) {
			continue
		}
		common++
		if s.host && m.remote != nil {
			s.relays[id] = m.remote.via
		}
		for _, p := range m.members {
			var v *sharedState
			if m.remote == nil {
				v = m.direct
			} else if s.host && m.remote.via != p {
				v = m.remote.view
			}
			outgoing[p].Devices[id] = v
			if signal.ID != "" {
				outgoing[p].Locks[id] = signal
			}
		}
	}
	s.turns = next
	for p, frame := range outgoing {
		p.send(frame)
	}
	s.mu.Lock()
	s.common = common
	s.mu.Unlock()
	if learned != nil {
		g.cfg.Sync = learned
		changed = true
	}
	if changed {
		if err := writeConfig(g.cfg); err != nil {
			s.mu.Lock()
			s.problem = "Could not save group settings. Check access to the settings file."
			s.mu.Unlock()
		}
	}
}

// The host combines reports only for the elected controller's current lock.
// Clients publish only their own report, even when the host relays a lock
// between two clients. Empty reports keep the controller's view fresh.
func (m *syncMatch) lockSignal(host bool) lockSignal {
	view := m.direct
	if m.remote != nil {
		view = m.remote.view
	}
	var others, local lockSignal
	fresh := len(m.members) > 0 && !m.stale
	if fresh && view != nil && view.Lock != "" && view.LockID != "" {
		others.ID = view.LockID
		for _, report := range m.signals {
			if report.ID == others.ID {
				others.Request = others.Request || report.Request
				others.Available = others.Available || report.Available
				others.Active = others.Active || report.Active
			}
		}
	}
	if m.local != nil {
		local = m.local.syncOutput(view, others, fresh)
	}
	if !host {
		return local
	}
	others.Request = others.Request || local.Request
	others.Available = others.Available || local.Available
	others.Active = others.Active || local.Active
	return others
}

func (b *blocks) replaceSources(addr string, sources []string) {
	if len(sources) == 0 {
		delete(b.Sources, addr)
		return
	}
	if b.Sources == nil {
		b.Sources = make(map[string][]string)
	}
	b.Sources[addr] = slices.Clone(sources)
}

func (h *Headset) follow(r *remoteControl, local string, resume bool) {
	h.connectionMu.Lock()
	defer h.connectionMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if r == nil {
		if h.remote != nil {
			h.stopCallOutput()
			h.requestID = ""
			h.remote = nil
			if resume && h.enabled && h.autoReconnect {
				h.startLocked()
			}
		}
		return
	}
	if !h.enabled {
		return
	}
	if h.link != nil {
		// Simultaneous successful dials. Release our native playback fix and
		// control session while preserving the user's Connect preference.
		h.mu.Unlock()
		h.disconnectLocked()
		h.mu.Lock()
		h.enabled = true
	}
	if old := h.remote; old != nil && old.via != r.via {
		h.stopCallOutput()
		h.requestID = ""
	}
	h.remote = r
	h.local = local
	if h.running {
		poke(h.wake)
	}
}

// Stream our group's capture to the peers that asked for it. A client
// streams to the host, which relays to other clients. Caller holds owner.edit.
func (s *syncGroup) feed(peers []*syncPeer, group string) {
	hub, member := &s.owner.playback.hub, s.owner.cfg.Member
	for p, f := range s.listeners {
		if f.group != group || !slices.Contains(peers, p) {
			hub.unsubscribe(f.sub)
			delete(s.listeners, p)
		}
	}
	for _, p := range peers {
		if s.listeners[p] != nil {
			continue
		}
		if s.listeners == nil {
			s.listeners = map[*syncPeer]*groupFeed{}
		}
		s.listeners[p] = &groupFeed{group, hub.subscribe(codecADPCM, func(pkt []byte) { p.sendAudio(audioFrame(group, member, pkt)) })}
	}
}

func (s *syncGroup) relayAudio(from *syncPeer, data []byte) {
	group, source, pkt, ok := parseAudioFrame(data)
	if !ok {
		return
	}
	s.owner.deliverAudio(group, source, pkt)
	if !s.host {
		return
	}
	frame := audioFrame(group, source, pkt)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p != from && p.ctx.Err() == nil && p.hears && slices.Contains(p.listen, group) {
			p.sendAudio(frame)
		}
	}
}

func syncAction(a cmdArgs) bool {
	switch a.Action {
	case "refresh", "eq_bands", "eq_preset", "noise", "lock", "play_here", "block_source":
		return true
	case "device":
		return a.Op == "connect" || a.Op == "disconnect"
	}
	return false
}

func (s *syncGroup) execute(from *syncPeer, a cmdArgs) error {
	g := s.owner
	if a.Action == "broadcast" && s.standIn {
		return errors.New(standInNotice)
	}
	if a.Action == "broadcast" && s.host {
		g.edit.Lock()
		defer g.edit.Unlock()
		if g.syncing != s || from.ctx.Err() != nil {
			return errSyncLost
		}
		return g.editGroupsLocked(a)
	}
	if !syncAction(a) || checkMAC(a.Address) != nil {
		return errSyncUnavailable
	}
	g.edit.Lock()
	if g.syncing != s || from.ctx.Err() != nil {
		g.edit.Unlock()
		return errSyncLost
	}
	id := s.id(a.Address)
	s.mu.Lock()
	_, shared := from.devices[id]
	s.mu.Unlock()
	if !shared {
		g.edit.Unlock()
		return errControlMoved
	}
	if via := s.relays[id]; via != nil {
		g.edit.Unlock()
		if via == from {
			return errControlMoved
		}
		return via.request(a)
	}
	h, err := g.lookup(a.Address)
	if err != nil {
		g.edit.Unlock()
		return errControlMoved
	}
	h.mu.Lock()
	direct := h.address == a.Address && h.enabled && h.link != nil && h.state.Status == "connected"
	h.mu.Unlock()
	defer g.edit.Unlock()
	if !direct {
		return errControlMoved
	}
	switch a.Action {
	case "lock":
		if len(a.Code) > 64 {
			return errors.New("invalid lock request")
		}
		return h.applyLock(a.MAC, true, a.Code)
	case "block_source":
		return g.changeLocked(a)
	}
	return h.command(a)
}

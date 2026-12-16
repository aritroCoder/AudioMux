package main

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// A broadcast group plays one computer's audio on a set of audio devices,
// which may be paired with any member of the Bluetooth group. Each computer
// sources at most one group and each device belongs to at most one group.
type broadcastGroup struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Source    string   `json:"source"` // member ID
	Devices   []string `json:"devices"`
	Active    bool     `json:"active,omitempty"`
	Exclusive bool     `json:"exclusive,omitempty"`
}

// The sync host owns the plan. Other members only cache its latest copy.
type broadcastPlan struct {
	Version uint64           `json:"version"`
	Groups  []broadcastGroup `json:"groups"`
}

// Members are AudioMux installations. Android hides its Bluetooth address,
// so a random installation ID identifies each one.
type groupMember struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Address  string         `json:"address,omitempty"`
	Platform string         `json:"platform"`
	Capture  bool           `json:"capture,omitempty"` // a capture source is configured
	Devices  []memberDevice `json:"devices,omitempty"`
	// Group audio between computers. Older members omit these.
	Audio  int               `json:"audio,omitempty"`  // plays audio streamed from another member
	Stream []string          `json:"stream,omitempty"` // LAN endpoints serving this member's group
	Links  map[string]string `json:"links,omitempty"`  // group ID -> "lan" or "bluetooth" while receiving
}

// What one member knows about an audio device.
type memberDevice struct {
	Address   string `json:"address"`
	Name      string `json:"name"`
	Kind      string `json:"kind,omitempty"`
	Connected bool   `json:"connected,omitempty"`
	Control   bool   `json:"control,omitempty"` // this member holds the headset's control link
	Lock      string `json:"lock,omitempty"`    // source the headset holds playback on
	Route     string `json:"route,omitempty"`   // shared playback status on this member
	Wired     bool   `json:"wired,omitempty"`   // plugged into this member, never shared with another
}

type groupStatus struct {
	broadcastGroup
	Online  bool `json:"online"`            // the source is reachable
	Release int  `json:"release,omitempty"` // seconds until an absent source's devices are released
}

type broadcastView struct {
	Self     string        `json:"self"`
	Version  uint64        `json:"version"`
	Editable bool          `json:"editable"`
	Problem  string        `json:"problem,omitempty"`
	Groups   []groupStatus `json:"groups"`
	Members  []groupMember `json:"members"`
}

const maxGroups, maxGroupDevices, maxMembers, maxMemberDevices = 16, 32, 8, 32

// Devices stay held this long after their source disappears, so a restart
// or a short Bluetooth dropout does not hand them to another source.
var sourceGrace = 60 * time.Second

var listPaired = pairedDevices

type groupState struct {
	run sync.Mutex // one reconciliation at a time

	mu        sync.Mutex
	self      groupMember
	view      *broadcastView
	receivers map[string]*audioReceiver // group ID -> stream from another member, replaced under edit
	serving   string                    // the group this computer streams to other members

	// Protected by headsetGroup.edit.
	server    *audioServer
	members   []groupMember
	seen      map[string]time.Time // group ID -> last time its source was reachable
	addresses map[string]string    // member ID -> last known Bluetooth address
	auto      map[string]bool      // control links opened only for a group
	mirrors   map[string]bool      // auto links opened to follow another member's control link
	declined  map[string]bool      // auto links the user disconnected

	// Owned by the reconciler.
	paired    []pairedDevice
	address   string
	refreshed time.Time
	started   time.Time
	wake      chan struct{}
	wired     []wiredOutput
	twins     map[string]bool // wired keys seen on more than one output
	plugged   []wiredDevice
	wiredAt   time.Time
	routing   bool // a wired headset plays a group, so watch for it being unplugged
}

func newID() string { return rand.Text()[:16] }

func validID(id string) bool {
	return len(id) > 0 && len(id) <= 32 && strings.IndexFunc(id, func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) < 0
}

func validLabel(s string, n int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= n && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validMAC(mac string) bool { return checkMAC(mac) == nil && mac == strings.ToUpper(mac) }

func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (p broadcastPlan) clone() broadcastPlan {
	p.Groups = slices.Clone(p.Groups)
	for i := range p.Groups {
		p.Groups[i].Devices = slices.Clone(p.Groups[i].Devices)
	}
	return p
}

func (p broadcastPlan) validate() error {
	if len(p.Groups) > maxGroups {
		return fmt.Errorf("create at most %d broadcast subgroups", maxGroups)
	}
	ids, sources, devices := map[string]bool{}, map[string]string{}, map[string]string{}
	for _, gr := range p.Groups {
		if !validID(gr.ID) || ids[gr.ID] || !validID(gr.Source) {
			return errors.New("invalid broadcast subgroup")
		}
		if gr.Name == "" || gr.Name != strings.TrimSpace(gr.Name) || !validLabel(gr.Name, 40) {
			return errors.New("name the subgroup with up to 40 characters")
		}
		if len(gr.Devices) > maxGroupDevices {
			return fmt.Errorf("add at most %d audio devices to a subgroup", maxGroupDevices)
		}
		ids[gr.ID] = true
		if other, ok := sources[gr.Source]; ok {
			return fmt.Errorf("that computer already broadcasts “%s”", other)
		}
		sources[gr.Source] = gr.Name
		for _, d := range gr.Devices {
			if !validMAC(d) {
				return errors.New("invalid audio device address")
			}
			if other, ok := devices[d]; ok {
				return fmt.Errorf("a device can be in one subgroup only. It is already in “%s”", other)
			}
			devices[d] = gr.Name
		}
	}
	return nil
}

// Reports arrive from other members. Bound everything the dashboard renders.
func (m *groupMember) valid() bool {
	if !validID(m.ID) || !validLabel(m.Name, 64) || m.Address != "" && !validMAC(m.Address) ||
		!validID(m.Platform) || len(m.Devices) > maxMemberDevices || m.Audio < 0 || m.Audio > 1 || len(m.Stream) > 4 || len(m.Links) > maxGroups {
		return false
	}
	for _, addr := range m.Stream {
		if !validStream(addr) {
			return false
		}
	}
	for id, link := range m.Links {
		if !validID(id) || link != "lan" && link != "bluetooth" {
			return false
		}
	}
	for _, d := range m.Devices {
		if !validMAC(d.Address) || !validLabel(d.Name, 64) || d.Kind != "" && d.Kind != "sony" && d.Kind != "galaxy" ||
			d.Lock != "" && !validMAC(d.Lock) || !validLabel(d.Route, 120) {
			return false
		}
	}
	return true
}

func hostName() string {
	if runtime.GOOS == "android" {
		return "Android phone"
	}
	name, _ := os.Hostname()
	if name = strings.TrimSuffix(name, ".local"); name == "" || name == "localhost" {
		name = "Computer"
	}
	return clip(name, 40)
}

// Shared playback used to be one local mode. Keep an active share playing
// on the same headsets, now as a group sourced by this computer.
func legacyPlan(c config, member string) *broadcastPlan {
	p := &broadcastPlan{}
	if c.Playback == "" {
		return p
	}
	var devices []string
	add := func(addr string) {
		addr = strings.ToUpper(addr)
		if validMAC(addr) && !slices.Contains(devices, addr) && len(devices) < maxGroupDevices {
			devices = append(devices, addr)
		}
	}
	switch c.Mix.Mode {
	case "solo": // backups only played when the target was missing
		add(c.Mix.Target)
	case "private":
		for addr, v := range c.Mix.Devices {
			if v.Include {
				add(addr)
			}
		}
	default:
		for _, addr := range c.Addresses {
			add(addr)
		}
	}
	if len(devices) > 0 {
		slices.Sort(devices)
		p.Version = 1
		p.Groups = []broadcastGroup{{ID: newID(), Name: "Shared playback", Source: member, Devices: devices, Active: true}}
	}
	return p
}

func (g *headsetGroup) startGroups() {
	gs := &g.groups
	gs.wake = make(chan struct{}, 1)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			g.reconcileGroups()
			select {
			case <-tick.C:
			case <-gs.wake:
			}
			g.mu.RLock()
			closed := g.closed
			g.mu.RUnlock()
			if closed {
				return
			}
		}
	}()
}

func (g *headsetGroup) wakeGroups() {
	if g.groups.wake != nil {
		poke(g.groups.wake)
	}
}

func (g *headsetGroup) groupView() *broadcastView {
	g.groups.mu.Lock()
	defer g.groups.mu.Unlock()
	return g.groups.view
}

func (g *headsetGroup) groupSelf() groupMember {
	g.groups.mu.Lock()
	defer g.groups.mu.Unlock()
	return g.groups.self
}

// Caller holds edit.
func (g *headsetGroup) memberReport() groupMember {
	gs := &g.groups
	m := groupMember{ID: g.cfg.Member, Name: hostName(), Address: gs.address, Platform: runtime.GOOS,
		Capture: g.playback.backend != nil && g.cfg.Playback != ""}
	if !validMAC(m.Address) {
		m.Address = ""
	}
	if g.playback.backend != nil {
		m.Audio = 1
	}
	if gs.server != nil {
		m.Stream = lanAddresses(gs.server.port) // networks change while a group plays
	}
	gs.mu.Lock()
	for id, rc := range gs.receivers {
		if link := rc.in.transport(); link != "" {
			if m.Links == nil {
				m.Links = map[string]string{}
			}
			m.Links[id] = link
		}
	}
	gs.mu.Unlock()
	devices := map[string]*memberDevice{}
	for _, p := range gs.paired {
		addr := strings.ToUpper(p.Address)
		if validMAC(addr) {
			devices[addr] = &memberDevice{Address: addr, Name: clip(cmp.Or(p.Name, addr), 64), Kind: p.Kind, Connected: p.Connected != nil && *p.Connected}
		}
	}
	for addr, s := range g.cfg.Wired {
		devices[addr] = &memberDevice{Address: addr, Name: s.Name, Wired: true}
	}
	for _, d := range gs.plugged {
		devices[d.address] = &memberDevice{Address: d.address, Name: d.name, Connected: true, Wired: true}
	}
	var outputs map[string]string
	if s := g.playback.snapshot(); s != nil {
		outputs = s.Outputs
	}
	for _, h := range g.all() {
		h.mu.Lock()
		addr, direct, lock, model, kind := h.address, h.link != nil && h.state.Status == "connected", h.lock, h.state.Model, h.state.Kind
		h.mu.Unlock()
		d := devices[addr]
		if d == nil && validMAC(addr) && direct {
			d = &memberDevice{Address: addr, Name: clip(cmp.Or(model, addr), 64), Kind: kind}
			devices[addr] = d
		}
		if d != nil && direct {
			d.Control, d.Connected, d.Lock = true, true, lock
		}
	}
	for addr, status := range outputs {
		if d := devices[addr]; d != nil {
			d.Route = clip(status, 120)
		}
	}
	for _, d := range devices {
		m.Devices = append(m.Devices, *d)
	}
	// Keep the most useful entries when a computer has many paired devices.
	slices.SortFunc(m.Devices, func(a, b memberDevice) int {
		rank := func(d memberDevice) int {
			return btoi(d.Control) + btoi(d.Connected) + btoi(d.Route != "") + btoi(d.Kind != "")
		}
		return cmp.Or(rank(b)-rank(a), strings.Compare(a.Address, b.Address))
	})
	if len(m.Devices) > maxMemberDevices {
		m.Devices = m.Devices[:maxMemberDevices]
	}
	slices.SortFunc(m.Devices, func(a, b memberDevice) int { return strings.Compare(a.Address, b.Address) })
	return m
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Caller holds edit. The host always sends a plan, even an empty one, so
// a plan from an older host is never mistaken for "no groups".
func (g *headsetGroup) groupInputs(self groupMember) (plan broadcastPlan, members []groupMember, editable bool, problem string) {
	if g.cfg.Broadcast != nil {
		plan = g.cfg.Broadcast.clone()
	}
	members = []groupMember{self}
	add := func(m groupMember) {
		if len(members) < maxMembers && !slices.ContainsFunc(members, func(o groupMember) bool { return o.ID == m.ID }) {
			members = append(members, m)
		}
	}
	g.mu.RLock()
	s := g.syncing
	g.mu.RUnlock()
	if s == nil {
		return plan, members, true, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host {
		for _, p := range s.peers {
			if p.ctx.Err() == nil && p.member != nil {
				add(*p.member)
			}
		}
		if s.standIn {
			plan = broadcastPlan{}
			if c := g.cfg.Sync; c != nil && c.Plan != nil {
				plan = c.Plan.clone()
			}
			return plan, members, false, standInNotice
		}
		return plan, members, true, s.outdated()
	}
	for _, p := range s.peers {
		if p.ctx.Err() == nil && p.plan != nil {
			for _, m := range p.members {
				add(m)
			}
			if s.upstream != s.address {
				return p.plan.clone(), members, false, standInNotice
			}
			return p.plan.clone(), members, true, s.outdated()
		}
	}
	if len(s.peers) > 0 {
		return plan, members, false, "Update AudioMux on the group host to edit broadcast subgroups."
	}
	return plan, members, false, "The group host is offline. Showing the last saved subgroups."
}

func (g *headsetGroup) reconcileGroups() {
	gs := &g.groups
	gs.run.Lock()
	defer gs.run.Unlock()
	if view := g.groupView(); time.Since(gs.refreshed) >= 30*time.Second ||
		view != nil && (len(view.Groups) > 0 || len(view.Members) > 1) && time.Since(gs.refreshed) >= 5*time.Second {
		// OS queries can be slow. Never hold a lock while asking.
		if list, err := listPaired(); err == nil {
			gs.paired = list
		}
		gs.address = strings.ToUpper(hostAddress())
		gs.refreshed = time.Now()
	}
	// A headphone jack can fall back to the laptop speakers when unplugged,
	// so check every tick while one plays a group.
	if since := time.Since(gs.wiredAt); g.playback.backend != nil && (since >= 5*time.Second || gs.routing && since >= time.Second) {
		gs.wired, _ = g.playback.backend.wired() // after a failed scan, play to no wired headset
		gs.wiredAt = time.Now()
	}
	g.edit.Lock()
	defer g.edit.Unlock()
	g.mu.RLock()
	closed := g.closed
	g.mu.RUnlock()
	if closed {
		return
	}
	if g.cfg.Member == "" {
		g.cfg.Member = newID()
	}
	if gs.started.IsZero() {
		gs.started = time.Now()
	}
	if gs.twins == nil {
		gs.twins = map[string]bool{}
	}
	gs.plugged = wiredDevices(gs.wired, g.cfg.Member, gs.twins, g.cfg.Wired)
	self := g.memberReport()
	gs.mu.Lock()
	gs.self = self
	gs.mu.Unlock()
	plan, members, editable, problem := g.groupInputs(self)
	if saved := g.cfg.Broadcast; saved != nil && !reflect.DeepEqual(plan, *saved) || saved == nil && len(plan.Groups) > 0 {
		// Cache the host's plan for when it is out of range.
		c := g.cfg
		c.Broadcast = &plan
		if err := writeConfig(c); err != nil && problem == "" {
			problem = "Could not save broadcast subgroups. Check access to the settings file."
		}
		g.cfg = c
	}
	g.rememberWired(plan)
	slices.SortStableFunc(members[1:], func(a, b groupMember) int { return strings.Compare(a.Name, b.Name) })
	gs.members = members

	now := time.Now()
	online := map[string]groupMember{}
	if gs.seen == nil {
		gs.seen, gs.addresses, gs.auto, gs.mirrors, gs.declined = map[string]time.Time{}, map[string]string{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	controlled := map[string]bool{} // headsets another member holds the control link of
	wired := map[string]bool{}
	for _, m := range members {
		online[m.ID] = m
		if m.Address != "" {
			gs.addresses[m.ID] = m.Address
		}
		for _, d := range m.Devices {
			if d.Control && m.ID != self.ID {
				controlled[strings.ToUpper(d.Address)] = true
			}
			wired[d.Address] = wired[d.Address] || d.Wired
		}
	}
	view := &broadcastView{Self: self.ID, Version: plan.Version, Editable: editable, Problem: problem, Members: members, Groups: []groupStatus{}}
	holds, live := map[string]groupHold{}, map[string]bool{}
	var mine *broadcastGroup
	var local []routeTarget
	remote := map[string][]routeTarget{}
	g.mu.RLock()
	owners := maps.Clone(g.byAddress)
	g.mu.RUnlock()
	plugged := map[string]string{}
	for _, d := range gs.plugged {
		plugged[d.address] = d.id
	}
	// Only the computer a wired headset is plugged into can play it.
	target := func(addr string) (routeTarget, bool) {
		if id, ok := plugged[addr]; ok {
			return routeTarget{address: addr, output: id}, true
		}
		return routeTarget{address: addr, owner: owners[addr]}, !wired[addr]
	}
	gs.routing = false
	for i, gr := range plan.Groups {
		_, up := online[gr.Source]
		if up {
			gs.seen[gr.ID] = now
		} else if _, ok := gs.seen[gr.ID]; !ok {
			gs.seen[gr.ID] = gs.started
		}
		left := sourceGrace - now.Sub(gs.seen[gr.ID])
		st := groupStatus{broadcastGroup: gr, Online: up}
		on := gr.Active && (up || left > 0)
		if on && !up {
			st.Release = int((left + time.Second - 1) / time.Second)
		}
		view.Groups = append(view.Groups, st)
		if !on {
			continue
		}
		// Without a stream, the source's own output is all a device can play.
		streams := up && online[gr.Source].Capture && online[gr.Source].Audio > 0
		for _, d := range gr.Devices {
			by := gr.Source
			if streams {
				by = carrier(gr.Source, d, members)
			}
			// Hold the device on the computer that plays it.
			holds[d] = groupHold{ID: gr.ID, Name: gr.Name, Target: cmp.Or(gs.addresses[by], gs.addresses[gr.Source]), Exclusive: gr.Exclusive}
			live[d] = true
			t, ok := target(d)
			if !ok || by != self.ID {
				continue
			}
			gs.routing = gs.routing || t.output != ""
			if gr.Source == self.ID {
				local = append(local, t)
			} else {
				remote[gr.ID] = append(remote[gr.ID], t)
			}
		}
		if gr.Source == self.ID {
			mine = &plan.Groups[i]
		}
	}
	for id := range gs.seen {
		if !slices.ContainsFunc(plan.Groups, func(gr broadcastGroup) bool { return gr.ID == id }) {
			delete(gs.seen, id)
		}
	}
	g.controlGroupDevices(live, controlled)
	for _, h := range g.all() {
		h.mu.Lock()
		addr := h.address
		h.mu.Unlock()
		h.holdForGroup(holds[addr])
	}
	serve := ""
	if mine != nil && g.cfg.Playback != "" {
		g.steer(g.cfg.Playback, local)
		if len(local) < len(mine.Devices) {
			serve = mine.ID
		}
	} else {
		g.steer("", nil)
	}
	g.stream(serve, remote, plan, online)
	gs.mu.Lock()
	gs.view = view
	gs.mu.Unlock()
}

// Keep wired headsets plugged in now or included in a subgroup, so an
// unplugged one still shows by name and keeps its output. Caller holds edit.
func (g *headsetGroup) rememberWired(plan broadcastPlan) {
	keep := map[string]wiredSaved{}
	for _, gr := range plan.Groups {
		for _, d := range gr.Devices {
			if s, ok := g.cfg.Wired[d]; ok {
				keep[d] = s
			}
		}
	}
	for _, d := range g.groups.plugged {
		keep[d.address] = wiredSaved{d.name, d.key, d.id, d.bound}
	}
	if maps.Equal(keep, g.cfg.Wired) {
		return
	}
	c := g.cfg
	c.Wired = keep
	if writeConfig(c) == nil {
		g.cfg = c
	}
}

// Each device plays from one computer: the source when the device is
// connected to it, otherwise the desktop member with the lowest ID that has
// it connected. Every member computes the same answer from the same reports.
func carrier(source, addr string, members []groupMember) string {
	best := ""
	for _, m := range members {
		if !slices.ContainsFunc(m.Devices, func(d memberDevice) bool { return d.Address == addr && d.Connected }) {
			continue
		}
		if m.ID == source {
			return source
		}
		if m.Audio > 0 && m.Address != "" && (best == "" || m.ID < best) {
			best = m.ID
		}
	}
	return cmp.Or(best, source)
}

// Serve this computer's group to other members, and receive the groups whose
// devices this computer carries. Caller holds edit.
func (g *headsetGroup) stream(serve string, remote map[string][]routeTarget, plan broadcastPlan, online map[string]groupMember) {
	gs := &g.groups
	g.mu.RLock()
	s := g.syncing
	g.mu.RUnlock()
	if s == nil || g.playback.backend == nil {
		serve, remote = "", nil
	}
	if gs.server != nil && (serve == "" || gs.server.code != s.code) {
		gs.server.stop()
		gs.server = nil
	}
	if serve != "" && gs.server == nil {
		// A listener that can't start leaves the Bluetooth fallback.
		gs.server, _ = startAudioServer(s.code, serve, &g.playback.hub)
	}
	if gs.server != nil {
		gs.server.group.Store(serve)
	}
	gs.mu.Lock()
	gs.serving = serve
	old := gs.receivers
	gs.receivers = map[string]*audioReceiver{}
	specs := map[string]receiveSpec{}
	for _, gr := range plan.Groups {
		id, targets := gr.ID, remote[gr.ID]
		if len(targets) == 0 {
			continue
		}
		addrs := online[gr.Source].Stream
		rc := old[id]
		if rc == nil || rc.code != s.code || rc.source != gr.Source {
			rc = startAudioReceiver(s.code, id, addrs)
			rc.source = gr.Source
		} else {
			rc.setAddresses(addrs)
		}
		gs.receivers[id] = rc
		specs[id] = receiveSpec{&rc.in, targets}
	}
	gs.mu.Unlock()
	g.receive(specs)
	for id, rc := range old {
		if gs.receivers[id] != rc {
			rc.stop()
		}
	}
}

func (g *headsetGroup) stopStreams() { g.stream("", nil, broadcastPlan{}, nil) }

// Groups this computer receives while their LAN stream is down.
func (g *headsetGroup) bluetoothListens() []string {
	gs := &g.groups
	gs.mu.Lock()
	defer gs.mu.Unlock()
	var out []string
	for id, rc := range gs.receivers {
		if !rc.in.lan.Load() {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (g *headsetGroup) servingGroup() string {
	g.groups.mu.Lock()
	defer g.groups.mu.Unlock()
	return g.groups.serving
}

func (g *headsetGroup) deliverAudio(group, source string, pkt []byte) {
	g.groups.mu.Lock()
	rc := g.groups.receivers[group]
	g.groups.mu.Unlock()
	if rc != nil && rc.source == source {
		rc.in.push(pkt, "bluetooth")
	}
}

// Open the control link of each lockable headset this computer is connected
// to, so its group lock can be enforced. With Bluetooth sync, members take
// turns and share a single link. A paired headset that another member
// controls is followed too, so it shows as synced without pressing Connect.
// Automatic links never page the headset. Caller holds edit.
func (g *headsetGroup) controlGroupDevices(live, controlled map[string]bool) {
	gs := &g.groups
	if g.byAddress == nil {
		return
	}
	for _, p := range gs.paired {
		addr := strings.ToUpper(p.Address)
		group := live[addr] && p.Kind != "" && p.Connected != nil && *p.Connected
		if !group && !controlled[addr] || gs.declined[addr] || slices.Contains(g.cfg.Headsets, addr) {
			continue
		}
		g.mu.RLock()
		h := g.byAddress[addr]
		g.mu.RUnlock()
		if h != nil {
			h.mu.Lock()
			enabled := h.enabled
			h.mu.Unlock()
			if enabled {
				continue
			}
		}
		if g.controller(addr, false).connect(addr) == nil {
			gs.auto[addr] = true
			if !group {
				gs.mirrors[addr] = true
			}
		}
	}
	for addr := range gs.auto {
		if controlled[addr] && !live[addr] {
			gs.mirrors[addr] = true
		}
		h, err := g.lookup(addr)
		// Keep a followed headset while the group still shares it, including
		// after this computer takes over its control link.
		keep := live[addr] && !gs.mirrors[addr] || controlled[addr] || gs.mirrors[addr] && err == nil && h.engaged()
		if keep && !slices.Contains(g.cfg.Headsets, addr) {
			continue
		}
		g.releaseAuto(addr)
	}
	for addr := range gs.declined {
		if !live[addr] && !controlled[addr] {
			delete(gs.declined, addr)
		}
	}
}

// Caller holds edit.
func (g *headsetGroup) releaseAuto(addr string) {
	delete(g.groups.auto, addr)
	delete(g.groups.mirrors, addr)
	if h, err := g.lookup(addr); err == nil && !slices.Contains(g.cfg.Addresses, addr) {
		h.disconnect()
	}
}

// Every edit names the plan version it was based on, so two dashboards
// cannot silently overwrite each other. Caller holds edit.
func (g *headsetGroup) editGroupsLocked(a cmdArgs) error {
	var plan broadcastPlan
	if g.cfg.Broadcast != nil {
		plan = g.cfg.Broadcast.clone()
	}
	if a.Version != plan.Version {
		return errors.New("broadcast subgroups changed on another device. Review them and try again")
	}
	if g.cfg.Member == "" {
		g.cfg.Member = newID()
	}
	members := g.groups.members
	if len(members) == 0 {
		members = []groupMember{{ID: g.cfg.Member, Platform: runtime.GOOS}}
	}
	index := slices.IndexFunc(plan.Groups, func(gr broadcastGroup) bool { return gr.ID == a.Code })
	switch a.Op {
	case "save":
		if a.Group == nil {
			return errors.New("missing broadcast subgroup")
		}
		n := *a.Group
		n.Name = strings.TrimSpace(n.Name)
		if n.Source == "" {
			return errors.New("choose the computer that plays this subgroup")
		}
		var old broadcastGroup
		if n.ID == "" {
			n.ID = newID()
			index = -1
		} else if index = slices.IndexFunc(plan.Groups, func(gr broadcastGroup) bool { return gr.ID == n.ID }); index < 0 {
			return errors.New("this broadcast subgroup was deleted on another device")
		} else {
			old = plan.Groups[index]
		}
		if n.Source != old.Source {
			i := slices.IndexFunc(members, func(m groupMember) bool { return m.ID == n.Source })
			if i < 0 {
				return errors.New("choose a computer that is online in this group")
			}
			if members[i].Platform == "android" {
				return errors.New("Android can't broadcast. Choose a computer")
			}
		}
		devices := []string{}
		for _, d := range n.Devices {
			d = strings.ToUpper(d)
			if checkMAC(d) != nil {
				return errors.New("invalid audio device address")
			}
			known := slices.Contains(old.Devices, d) || slices.ContainsFunc(members, func(m groupMember) bool {
				return slices.ContainsFunc(m.Devices, func(x memberDevice) bool { return x.Address == d })
			})
			if !known {
				return errors.New("an audio device is no longer available. Refresh and try again")
			}
			if !slices.Contains(devices, d) {
				devices = append(devices, d)
			}
		}
		slices.Sort(devices)
		n.Devices = devices
		if index < 0 {
			plan.Groups = append(plan.Groups, n)
		} else {
			plan.Groups[index] = n
		}
	case "delete", "activate":
		if index < 0 {
			return errors.New("this broadcast subgroup was deleted on another device")
		}
		if a.Op == "delete" {
			plan.Groups = slices.Delete(plan.Groups, index, index+1)
		} else {
			plan.Groups[index].Active = a.On
		}
	default:
		return errors.New("unknown broadcast subgroup action")
	}
	if err := plan.validate(); err != nil {
		return err
	}
	plan.Version++
	c := g.cfg
	c.Broadcast = &plan
	if err := writeConfig(c); err != nil {
		return err
	}
	g.cfg = c
	g.wakeGroups()
	return nil
}

// Clients send group edits to the host, which owns the plan.
func (g *headsetGroup) groupHost() (*syncPeer, error) {
	g.mu.RLock()
	s := g.syncing
	g.mu.RUnlock()
	if s != nil && s.standIn {
		return nil, errors.New(standInNotice)
	}
	if s == nil || s.host {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.ctx.Err() == nil && p.plan != nil {
			return p, nil
		}
	}
	if len(s.peers) > 0 {
		return nil, errors.New("update AudioMux on the group host to edit broadcast subgroups")
	}
	return nil, errors.New("connect to the group host to edit broadcast subgroups")
}

// A computer leaving the group keeps only the groups it broadcasts itself.
// Caller holds edit.
func (g *headsetGroup) keepOwnGroups() {
	if g.cfg.Broadcast == nil {
		return
	}
	plan := g.cfg.Broadcast.clone()
	plan.Groups = slices.DeleteFunc(plan.Groups, func(gr broadcastGroup) bool { return gr.Source != g.cfg.Member })
	plan.Version++
	g.cfg.Broadcast = &plan
}

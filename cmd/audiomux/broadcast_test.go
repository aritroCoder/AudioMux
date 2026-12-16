//go:build !android

package main

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBroadcastPlanRules(t *testing.T) {
	ok := broadcastPlan{Groups: []broadcastGroup{
		{ID: "a", Name: "Living room", Source: "pc", Devices: []string{deskSony}},
		{ID: "b", Name: "Desk", Source: "mac", Devices: []string{deskBuds}},
	}}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(p *broadcastPlan){
		"shared source":   func(p *broadcastPlan) { p.Groups[1].Source = "pc" },
		"shared device":   func(p *broadcastPlan) { p.Groups[1].Devices = []string{deskBuds, deskSony} },
		"duplicate id":    func(p *broadcastPlan) { p.Groups[1].ID = "a" },
		"blank name":      func(p *broadcastPlan) { p.Groups[0].Name = " " },
		"long name":       func(p *broadcastPlan) { p.Groups[0].Name = strings.Repeat("x", 41) },
		"control char":    func(p *broadcastPlan) { p.Groups[0].Name = "a\nb" },
		"lowercase MAC":   func(p *broadcastPlan) { p.Groups[0].Devices = []string{strings.ToLower(deskSony)} },
		"bad source":      func(p *broadcastPlan) { p.Groups[0].Source = "../x" },
		"too many groups": func(p *broadcastPlan) { p.Groups = make([]broadcastGroup, maxGroups+1) },
	} {
		p := ok.clone()
		edit(&p)
		if p.validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	m := groupMember{ID: "pc", Name: "PC", Platform: "windows", Devices: []memberDevice{{Address: deskSony, Name: "Sony", Kind: "sony"}}}
	if !m.valid() {
		t.Fatal("valid member rejected")
	}
	for _, bad := range []func(*groupMember){
		func(m *groupMember) { m.Address = "nope" },
		func(m *groupMember) { m.Devices[0].Kind = "<script>" },
		func(m *groupMember) { m.Devices[0].Lock = "x" },
		func(m *groupMember) { m.Name = strings.Repeat("y", 65) },
		func(m *groupMember) { m.Devices = make([]memberDevice, maxMemberDevices+1) },
	} {
		c := m
		c.Devices = slices.Clone(m.Devices)
		bad(&c)
		if c.valid() {
			t.Errorf("invalid member accepted: %+v", c)
		}
	}
}

func TestBroadcastEditsEnforceMembership(t *testing.T) {
	desktopFakes(t)
	listPaired = func() ([]pairedDevice, error) {
		return []pairedDevice{{Address: deskSony, Name: "Sony", Kind: "sony"}, {Address: deskBuds, Name: "Speaker"}}, nil
	}
	t.Cleanup(func() { listPaired = func() ([]pairedDevice, error) { return nil, nil } })
	g := desktopHeadsets(config{Addresses: []string{}})
	defer g.shutdown()
	g.reconcileGroups()
	self := g.groupView().Self
	edit := func(op string, gr *broadcastGroup, code string, on bool) error {
		v := uint64(0)
		if p := g.cfg.Broadcast; p != nil {
			v = p.Version
		}
		return g.command(cmdArgs{Action: "broadcast", Op: op, Group: gr, Code: code, On: on, Version: v})
	}
	if err := edit("save", &broadcastGroup{Name: "One", Source: self, Devices: []string{strings.ToLower(deskSony), deskSony}}, "", false); err != nil {
		t.Fatal(err)
	}
	first := g.cfg.Broadcast.Groups[0]
	if !slices.Equal(first.Devices, []string{deskSony}) {
		t.Fatal("devices not normalized", first.Devices)
	}
	for name, gr := range map[string]broadcastGroup{
		"second source":  {Name: "Two", Source: self, Devices: []string{deskBuds}},
		"offline source": {Name: "Two", Source: "elsewhere", Devices: []string{deskBuds}},
		"unknown device": {Name: "Two", Source: self, Devices: []string{phone}},
	} {
		if err := edit("save", &gr, "", false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	first.Devices = append(first.Devices, deskBuds)
	if err := edit("save", &first, "", false); err != nil {
		t.Fatal(err)
	}
	if err := edit("activate", nil, "missing", true); err == nil {
		t.Fatal("activated a missing group")
	}
	if err := edit("delete", nil, first.ID, false); err != nil || len(loadConfig().Broadcast.Groups) != 0 {
		t.Fatal("delete failed", err)
	}
}

func TestBroadcastHoldLocksReconnectsAndReleases(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1), managePlayback: true}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = phone
	h.mu.Unlock()
	h.holdForGroup(groupHold{ID: "g", Name: "Desk", Target: laptop})
	waitUntil(t, func() bool {
		return lockedMAC(h) == laptop && playingFrom(state(h).Devices) == laptop && nativeSwitch(h, false)
	})
	for _, err := range []error{h.setLock(""), h.setLock(phone), h.command(cmdArgs{Action: "play_here", MAC: phone}),
		h.command(cmdArgs{Action: "device", Op: "disconnect", MAC: laptop}), h.blockSource(h.address, laptop, true)} {
		if err == nil || !strings.Contains(err.Error(), "Desk") {
			t.Fatal("manual control overrode the group:", err)
		}
	}
	// The target drops out. The hold waits quietly, and never pages the
	// headset back, which could push another of its devices off.
	f.push(kindCmd2, deviceList(0x39, 0, 1))
	waitUntil(t, func() bool { return lockedMAC(h) == "" })
	h.reconcile()
	connect, _ := deviceAction(*h.peripheral(), "connect", laptop)
	if f.didSend(connect.payload) {
		t.Fatal("asked the headset to connect to the hold target")
	}
	if s := state(h); s.Notice != nil && strings.Contains(s.Notice.Text, "released") {
		t.Fatal("reported a group hold as released")
	}
	f.push(kindCmd2, deviceList(0x39, 2, 1))
	waitUntil(t, func() bool { return lockedMAC(h) == laptop && playingFrom(state(h).Devices) == laptop })
	h.holdForGroup(groupHold{})
	waitUntil(t, func() bool { return lockedMAC(h) == "" && nativeSwitch(h, true) })
	if err := h.setLock(laptop); err != nil {
		t.Fatal("manual lock still refused after release:", err)
	}
}

func TestBroadcastExclusiveKeepsController(t *testing.T) {
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 1)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local = laptop
	h.mu.Unlock()
	h.holdForGroup(groupHold{ID: "g", Name: "Desk", Target: laptop, Exclusive: true})
	kick, _ := deviceAction(*h.peripheral(), "disconnect", phone)
	self, _ := deviceAction(*h.peripheral(), "disconnect", laptop)
	waitUntil(t, func() bool { return f.didSend(kick.payload) })
	if f.didSend(self.payload) {
		t.Fatal("disconnected the controlling computer")
	}
}

// The host makes a subgroup with a Sony that only the client is connected to.
// The headset is never paged over to the host, which could push another of
// its devices off. Once the host captures audio, the client carries it.
func TestBroadcastNeverPagesHeadsetToSource(t *testing.T) {
	sony, _ := desktopFakes(t)
	sony.deviceReply = deviceList(0x37, 0, 1) // the phone only
	code := newSyncCode(laptop)
	hub := testMember(t, syncFollower(deskBuds), true, code)
	client := testMember(t, makeController(config{Address: deskSony, AutoReconnect: new(false), HandsFree: new(false)}, true), false, code)
	for _, s := range []*syncGroup{hub, client} {
		g := s.owner
		g.playback.backend = &testMix{}
		g.playback.changed = make(chan struct{}, 1)
		g.playback.hub.changed = g.playback.changed
		g.groups.refreshed = time.Now().Add(time.Hour)
	}
	hub.owner.groups.address, client.owner.groups.address = laptop, phone
	testLink(t, hub, client)
	h := client.owner.current
	waitUntil(t, func() bool { return state(h).Status == "connected" })
	tick := func() {
		client.owner.reconcileGroups()
		client.reconcile()
		hub.reconcile()
		hub.owner.reconcileGroups()
		hub.reconcile()
		client.owner.reconcileGroups()
	}
	waitUntil(t, func() bool { tick(); return len(client.owner.groupView().Members) == 2 })
	hold := func() groupHold {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.hold
	}
	connect, _ := deviceAction(*h.peripheral(), "connect", laptop)
	hub.owner.edit.Lock()
	hub.owner.cfg.Broadcast = &broadcastPlan{Version: 1, Groups: []broadcastGroup{
		{ID: "g1", Name: "Hub", Source: hub.owner.cfg.Member, Devices: []string{deskSony}, Active: true}}}
	hub.owner.edit.Unlock()
	// Without an audio source there's nothing to stream, so the headset waits.
	waitUntil(t, func() bool { tick(); return hold().Target == laptop })
	for range 5 {
		tick()
		h.reconcile()
	}
	if sony.didSend(connect.payload) || lockedMAC(h) != "" {
		t.Fatal("pulled the headset over to the source")
	}

	hub.owner.edit.Lock()
	hub.owner.cfg.Playback, hub.owner.playback.capture = "virtual", "virtual"
	hub.owner.edit.Unlock()
	waitUntil(t, func() bool {
		tick()
		client.owner.groups.mu.Lock()
		receiving := client.owner.groups.receivers["g1"] != nil
		client.owner.groups.mu.Unlock()
		return receiving && hold().Target == phone && lockedMAC(h) == phone
	})
	if sony.didSend(connect.payload) {
		t.Fatal("pulled the headset over to the source")
	}
}

// A member that never pressed Connect still follows a paired headset another
// member controls, and counts every member, not only its link to the host.
func TestBluetoothSyncFollowsControlledHeadset(t *testing.T) {
	setup := func(t *testing.T) (hub, client *syncGroup, tick func(), follower func() *Headset) {
		desktopFakes(t)
		listPaired = func() ([]pairedDevice, error) {
			return []pairedDevice{{Address: deskSony, Name: "Sony", Kind: "sony", Connected: new(false)}}, nil
		}
		t.Cleanup(func() { listPaired = func() ([]pairedDevice, error) { return nil, nil } })
		code := newSyncCode(laptop)
		hub = testMember(t, makeController(config{Address: deskSony, AutoReconnect: new(false)}, true), true, code)
		client = testMember(t, makeController(config{AutoReconnect: new(false)}, false), false, code)
		other := testMember(t, makeController(config{AutoReconnect: new(false)}, false), false, code)
		for _, s := range []*syncGroup{client, other} {
			s.owner.cfg.Sync = &syncConfig{Code: code} // headsets added later take turns to dial
		}
		testLink(t, hub, client)
		testLink(t, hub, other)
		waitUntil(t, func() bool { return state(hub.owner.current).Status == "connected" })
		tick = func() {
			for _, s := range []*syncGroup{hub, client, other} {
				s.owner.reconcileGroups()
				s.reconcile()
			}
		}
		follower = func() *Headset { h, _ := client.owner.lookup(deskSony); return h }
		waitUntil(t, func() bool {
			tick()
			h := follower()
			return h != nil && h.engaged() && state(h).Status == "connected" && client.owner.syncStatus().Common == 1
		})
		if n := client.owner.syncStatus().Count; n != 2 {
			t.Fatal("client counted only its link to the host:", n)
		}
		return
	}

	t.Run("released when no member controls it", func(t *testing.T) {
		hub, client, tick, follower := setup(t)
		hub.owner.current.disconnect()
		waitUntil(t, func() bool {
			tick()
			h := follower()
			h.mu.Lock()
			defer h.mu.Unlock()
			return !h.enabled && !client.owner.groups.auto[deskSony]
		})
	})

	t.Run("disconnect opts out", func(t *testing.T) {
		_, client, tick, follower := setup(t)
		if err := client.owner.command(cmdArgs{Action: "disconnect", Address: deskSony}); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			tick()
		}
		if follower().engaged() || client.owner.groups.auto[deskSony] {
			t.Fatal("reopened a headset the user disconnected")
		}
	})
}

// Identical USB dongles, one for headphones and one for desk speakers: no
// plug, unplug or restart moves one's address, and so its subgroup, to the other.
func TestWiredAddresses(t *testing.T) {
	hp, sp, jack := wiredOutput{"usb:Dongle", "USB Audio", "a"}, wiredOutput{"usb:Dongle", "USB Audio", "b"}, wiredOutput{"jack:Headphones", "", "c"}
	twins, saved := map[string]bool{}, map[string]wiredSaved{}
	scan := func(outputs ...wiredOutput) []wiredDevice {
		list := wiredDevices(outputs, "pc", twins, saved)
		for _, d := range list { // as rememberWired does, for devices in a subgroup
			saved[d.address] = wiredSaved{d.name, d.key, d.id, d.bound}
		}
		return list
	}
	alone := scan(hp, jack)
	restart := func() { twins = map[string]bool{} }
	restart() // configured alone, then started with a twin already plugged in
	if both := scan(sp, hp); both[1].address != alone[0].address {
		t.Fatal("a twin present at startup took the assigned headset's place", both)
	}
	if got := scan(hp); got[0].address != alone[0].address {
		t.Fatal("unplugging the twin left the assigned headset offline")
	}
	if alone[0].address != wiredAddress("pc", "usb:Dongle") || alone[1].name != "jack:Headphones" {
		t.Fatal("a lone headset isn't keyed by name", alone)
	}
	for _, d := range alone {
		if b, _ := strconv.ParseUint(d.address[:2], 16, 8); !validMAC(d.address) || b&3 != 2 {
			t.Fatal("not a locally administered unicast address:", d.address)
		}
	}
	both := scan(hp, sp)
	if both[0].address != alone[0].address || both[1].address == alone[0].address {
		t.Fatal("plugging in a twin moved the assigned headset", both)
	}
	if got := scan(hp); got[0].address != alone[0].address {
		t.Fatal("unplugging the twin moved the assigned headset")
	}
	if got := scan(sp); got[0].address != both[1].address {
		t.Fatal("the twin inherited the unplugged headset's address")
	}
	for _, d := range []wiredDevice{both[1], alone[0]} { // after a restart, either one alone
		restart()
		if got := scan(wiredOutput{"usb:Dongle", "USB Audio", d.id}); got[0].address != d.address {
			t.Fatal("a restart moved a twin's address")
		}
	}
	if other := wiredDevices([]wiredOutput{hp}, "mac", map[string]bool{}, nil); other[0].address == alone[0].address {
		t.Fatal("two computers' headsets would merge into one device")
	}
}

// A wired headset joins subgroups like a paired one, plays only on the
// computer it is plugged into, and keeps its place while unplugged.
func TestWiredHeadsetInSubgroup(t *testing.T) {
	desktopFakes(t)
	mix := systemPlayback.(*testMix)
	mix.plugged = []wiredOutput{{"usb:HyperX", "HyperX Cloud Core", "hyperx"}}
	g := desktopHeadsets(config{Addresses: []string{}})
	defer g.shutdown()
	if err := g.command(cmdArgs{Action: "playback", Source: "virtual"}); err != nil {
		t.Fatal(err)
	}
	g.reconcileGroups()
	addr := wiredAddress(g.cfg.Member, "usb:HyperX")
	v := g.groupView()
	if i := slices.IndexFunc(v.Members[0].Devices, func(d memberDevice) bool { return d.Address == addr }); i < 0 ||
		!v.Members[0].Devices[i].Wired || !v.Members[0].Devices[i].Connected || v.Members[0].Devices[i].Name != "HyperX Cloud Core" {
		t.Fatal("wired headset not reported", v.Members[0].Devices)
	}
	save := broadcastGroup{Name: "Desk", Source: v.Self, Devices: []string{addr}, Active: true}
	if err := g.command(cmdArgs{Action: "broadcast", Op: "save", Group: &save}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { g.reconcileGroups(); return g.playback.snapshot().Outputs[addr] == "Routed" })
	g.edit.Lock()
	g.steer("", nil) // stop the worker before reading the fake outputs
	g.edit.Unlock()
	if mix.outputs["hyperx"] == nil || mix.outputs["buds"] != nil {
		t.Fatal("played to a Bluetooth lookup instead of the wired output", mix.outputs)
	}

	mix.plugged, g.groups.wiredAt = nil, time.Time{}
	g.reconcileGroups()
	v = g.groupView()
	i := slices.IndexFunc(v.Members[0].Devices, func(d memberDevice) bool { return d.Address == addr })
	if i < 0 || v.Members[0].Devices[i].Connected || v.Members[0].Devices[i].Name != "HyperX Cloud Core" || loadConfig().Wired[addr].Name != "HyperX Cloud Core" {
		t.Fatal("unplugged headset lost its name or place", v.Members[0].Devices)
	}
	if status, ok := g.playback.snapshot().Outputs[addr]; ok {
		t.Fatal("looked for an unplugged wired headset over Bluetooth:", status)
	}
}

// The host computer broadcasts. A client holds the Sony control link and edits
// the plan through the host. The client then holds the headset on the host.
func TestBroadcastAcrossBluetoothSync(t *testing.T) {
	sony, _ := desktopFakes(t)
	code := newSyncCode(laptop)
	hub := testMember(t, syncFollower(deskBuds), true, code)
	client := testMember(t, makeController(config{Address: deskSony, AutoReconnect: new(false), HandsFree: new(false)}, true), false, code)
	conn := testLink(t, hub, client)
	h := client.owner.current
	waitUntil(t, func() bool { return state(h).Status == "connected" })
	hub.owner.groups.address, hub.owner.groups.refreshed = laptop, time.Now()
	client.owner.groups.address, client.owner.groups.refreshed = phone, time.Now()
	tick := func() {
		client.owner.reconcileGroups()
		client.reconcile()
		hub.reconcile()
		hub.owner.reconcileGroups()
		hub.reconcile()
		client.owner.reconcileGroups()
	}
	waitUntil(t, func() bool {
		tick()
		v := client.owner.groupView()
		return v != nil && v.Editable && len(v.Members) == 2
	})
	source := hub.owner.groupView().Self
	err := client.owner.command(cmdArgs{Action: "broadcast", Op: "save", Group: &broadcastGroup{Name: "Hub", Source: source, Devices: []string{deskSony}, Active: true}})
	if err != nil {
		t.Fatal(err)
	}
	if hub.owner.cfg.Broadcast == nil || hub.owner.cfg.Broadcast.Version != 1 {
		t.Fatal("the host did not own the edit")
	}
	switchHere, _ := switchPlayback(laptop)
	waitUntil(t, func() bool { tick(); return lockedMAC(h) == laptop && sony.didSend(switchHere.payload) })
	if v := client.owner.groupView(); v.Version != 1 || !v.Groups[0].Online || loadConfig().Broadcast.Version != 1 {
		t.Fatal("client did not cache the host's plan")
	}
	if err := client.owner.command(cmdArgs{Action: "lock", Address: deskSony, MAC: phone}); err == nil {
		t.Fatal("manual lock overrode the group")
	}

	// The host disappears. The hold survives the grace period, then ends.
	conn.Close()
	waitUntil(t, func() bool { client.owner.reconcileGroups(); return !client.owner.groupView().Editable })
	if g := client.owner.groupView().Groups[0]; g.Online || g.Release == 0 || lockedMAC(h) != laptop {
		t.Fatalf("released before the grace period: %+v", g)
	}
	if err := client.owner.command(cmdArgs{Action: "broadcast", Op: "activate", Code: "x", Version: 1}); err == nil {
		t.Fatal("edited without the host")
	}
	old := sourceGrace
	sourceGrace = 0
	t.Cleanup(func() { sourceGrace = old })
	waitUntil(t, func() bool { client.owner.reconcileGroups(); return lockedMAC(h) == "" })
}

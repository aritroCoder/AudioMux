package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// Each desktop controller owns one Bluetooth address for its lifetime. The
// default is for the tray, startup and clients that don't specify an address.
// Ordinary commands release the registry lock before waiting for Bluetooth.
type headsetGroup struct {
	mu        sync.RWMutex
	current   *Headset
	byAddress map[string]*Headset
	closed    bool
	syncing   *syncGroup

	edit     sync.Mutex // serialize changes to the saved connection list and preferences
	cfg      config
	playback playbackRouter
	groups   groupState
}

// A stable installation ID, saved before any group can refer to it.
func ensureMember(c *config) {
	if c.Member == "" {
		c.Member = newID()
		writeConfig(*c)
	}
}

// Android's foreground/pause lifecycle still owns a single controller.
func groupFor(h *Headset) *headsetGroup {
	c := h.configSnapshot()
	g := &headsetGroup{current: h, cfg: c}
	if runtime.GOOS != "android" {
		g.byAddress = map[string]*Headset{c.Address: h}
		g.cfg.Addresses = []string{}
		h.mu.Lock()
		if h.enabled && c.Address != "" {
			g.cfg.Addresses = append(g.cfg.Addresses, c.Address)
		}
		h.mu.Unlock()
	}
	return g
}

func desktopHeadsets(c config) *headsetGroup {
	// A legacy file remembers just the last address. An explicit empty
	// list means the user disconnected every headset.
	if c.Addresses == nil {
		c.Addresses = []string{c.Address}
	}
	c.blocks = c.blocks.normalized()
	c.Address = strings.ToUpper(c.Address)
	addresses := []string{}
	for _, addr := range c.Addresses {
		addr = strings.ToUpper(addr)
		if checkMAC(addr) == nil && !slices.Contains(c.Headsets, addr) {
			addresses = toggleMAC(addresses, addr, true)
		}
	}
	if len(addresses) > 0 && !slices.Contains(addresses, c.Address) {
		c.Address = addresses[len(addresses)-1]
	}
	g := groupFor(makeController(c, len(addresses) > 0))
	g.cfg.Sync = c.Sync
	g.cfg.Addresses = addresses
	g.playback.backend = systemPlayback
	g.cfg.Playback, g.playback.capture = c.Playback, c.Playback
	g.cfg.Member, g.cfg.Broadcast, g.cfg.UpdateChannel = c.Member, c.Broadcast, c.UpdateChannel
	maps.DeleteFunc(c.Wired, func(addr string, s wiredSaved) bool {
		return !validMAC(addr) || s.Name == "" || !validLabel(s.Name, 64)
	})
	g.cfg.Wired = c.Wired
	ensureMember(&g.cfg)
	legacy := c.Mix.Mode != ""
	if legacy && c.Broadcast == nil {
		g.cfg.Broadcast = legacyPlan(c, g.cfg.Member)
	}
	c.Mix.Mode, c.Mix.Target, c.Mix.Fallback = "", "", false
	for addr, v := range c.Mix.Devices {
		v.Include = false
		c.Mix.Devices[addr] = v
	}
	if c.Mix.validate() != nil {
		c.Mix = mixSettings{}
	}
	g.cfg.Mix, g.playback.mix = c.Mix, c.Mix
	g.playback.changed = make(chan struct{}, 1)
	g.playback.hub.changed = g.playback.changed
	if legacy {
		writeConfig(g.cfg)
	}
	for _, addr := range addresses {
		g.controller(addr, true)
	}
	// Make saved source blocks available for editing even while offline.
	for addr := range g.cfg.Sources {
		g.controller(addr, false)
	}
	g.startSync()
	return g
}

// Caller holds edit. Offline controllers retain per-headset source rules and
// any pending restore of the Sony playback setting.
func (g *headsetGroup) controller(addr string, start bool) *Headset {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.byAddress == nil || addr == "" {
		return g.current
	}
	if h := g.byAddress[addr]; h != nil {
		return h
	}
	c := g.cfg
	c.Address = addr
	h := makeController(c, start)
	g.byAddress[addr] = h
	return h
}

func (g *headsetGroup) lookup(addr string) (*Headset, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed {
		return nil, errors.New("AudioMux is closing")
	}
	if addr == "" || g.byAddress == nil {
		return g.current, nil
	}
	h := g.byAddress[addr]
	if h == nil {
		return nil, errors.New("connect to this headset first")
	}
	return h, nil
}

func (g *headsetGroup) all() []*Headset {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.byAddress == nil {
		return []*Headset{g.current}
	}
	return slices.Collect(maps.Values(g.byAddress))
}

func (g *headsetGroup) snapshotJSON() ([]byte, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.byAddress == nil {
		return g.current.snapshotWith(nil, nil, g.syncStatus(), g.groupView())
	}
	others := make(map[string]json.RawMessage)
	for addr, h := range g.byAddress {
		if addr == "" || h == g.current {
			continue
		}
		data, err := h.snapshotJSON()
		if err != nil {
			return nil, err
		}
		others[addr] = data
	}
	return g.current.snapshotWith(others, g.playback.snapshot(), g.syncStatus(), g.groupView())
}

func (g *headsetGroup) shutdown() {
	g.edit.Lock()
	defer g.edit.Unlock()
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	g.mu.Unlock()
	g.stopSync()
	g.route("")
	var wg sync.WaitGroup
	for _, h := range g.all() {
		wg.Go(h.disconnect)
	}
	wg.Wait()
}

func (g *headsetGroup) command(a cmdArgs) error {
	a.Address = strings.ToUpper(a.Address)
	if a.Address != "" {
		if err := checkMAC(a.Address); err != nil {
			return err
		}
	}
	if syncAction(a) || a.Action == "power_off" || a.Action == "pairing_mode" || a.Action == "device" {
		h, err := g.lookup(a.Address)
		if err != nil {
			return err
		}
		h.mu.Lock()
		r, addr := h.remote, h.address
		if r != nil && a.Action == "lock" && (a.Address == "" || a.Address == addr) {
			a.Code = ""
			if a.MAC != "" {
				a.Code = rand.Text()
			}
			h.requestID = a.Code
		}
		h.mu.Unlock()
		if r != nil {
			if !syncAction(a) {
				return errors.New("use the controlling device for this action")
			}
			if a.Address != "" && a.Address != addr {
				return errControlMoved
			}
			a.Address = addr
			return r.via.request(a)
		}
	}
	if a.Action == "broadcast" {
		if via, err := g.groupHost(); err != nil {
			return err
		} else if via != nil {
			return via.request(a)
		}
	}
	switch a.Action {
	case "bluetooth_sync", "mix", "playback", "connect", "disconnect", "block_headset", "block_source", "auto_reconnect", "theme", "show_eq", "hands_free", "group_hands_free", "broadcast", "update_channel":
		return g.change(a)
	}
	h, err := g.lookup(a.Address)
	if err != nil {
		return err
	}
	if a.Action == "lock" {
		return h.setLock(a.MAC)
	}
	return h.command(a)
}

func (g *headsetGroup) change(a cmdArgs) error {
	g.edit.Lock()
	defer g.edit.Unlock()
	return g.changeLocked(a)
}

func (g *headsetGroup) changeLocked(a cmdArgs) error {
	h, err := g.lookup("")
	if err != nil {
		return err
	}
	addr := a.Address
	switch a.Action {
	case "bluetooth_sync":
		return g.configureSync(a)
	case "broadcast":
		return g.editGroupsLocked(a)
	case "mix":
		return g.setMix(a)
	case "playback":
		return g.setPlayback(a.Source)
	case "connect":
		if err := checkMAC(addr); err != nil {
			return err
		}
		if slices.Contains(g.cfg.Headsets, addr) {
			return errors.New("unblock this headset before connecting")
		}
		h = g.controller(addr, false)
		if err := h.connectNow(addr); err != nil {
			return err
		}
		delete(g.groups.auto, addr)
		delete(g.groups.mirrors, addr)
		delete(g.groups.declined, addr)
		g.mu.Lock()
		g.current = h
		g.mu.Unlock()
		g.cfg.Address = addr
		g.cfg.Addresses = toggleMAC(g.cfg.Addresses, addr, true)
	case "disconnect":
		if addr == "" {
			addr = g.cfg.Address
		}
		h, err = g.lookup(addr)
		if err != nil {
			return err
		}
		h.disconnect()
		if g.byAddress == nil {
			return nil
		}
		// Respect Disconnect while a group would reopen the link, until the group stops.
		delete(g.groups.auto, addr)
		delete(g.groups.mirrors, addr)
		if g.groups.declined != nil {
			g.groups.declined[addr] = true
		}
		g.forgetConnection(addr)
	case "block_headset":
		if err := checkMAC(addr); err != nil {
			return err
		}
		for _, link := range g.all() {
			if err := link.blockHeadset(addr, a.On); err != nil {
				return err
			}
		}
		g.cfg.Headsets = toggleMAC(g.cfg.Headsets, addr, a.On)
		if a.On && g.byAddress != nil {
			g.forgetConnection(addr)
		}
	case "block_source":
		if err := checkMAC(addr); err != nil {
			return err
		}
		h, err = g.lookup(addr)
		if err != nil {
			return err
		}
		if err := h.blockSource(addr, a.MAC, a.On); err != nil {
			return err
		}
		g.cfg.setSource(addr, strings.ToUpper(a.MAC), a.On)
	case "auto_reconnect":
		for _, link := range g.all() {
			link.setAutoReconnect(a.On)
		}
		g.cfg.AutoReconnect = &a.On
	case "theme":
		for _, link := range g.all() {
			if err := link.setTheme(a.Theme); err != nil {
				return err
			}
		}
		g.cfg.Theme = a.Theme
	case "show_eq":
		for _, link := range g.all() {
			link.mu.Lock()
			link.showEQ = a.On
			link.mu.Unlock()
		}
		g.cfg.ShowEQ = a.On
	case "update_channel":
		if a.Channel != "stable" && a.Channel != "preview" {
			return errors.New("unknown update channel")
		}
		g.cfg.UpdateChannel = a.Channel
	case "hands_free":
		for _, link := range g.all() {
			if err := link.setHandsFree(a.On); err != nil {
				return err
			}
		}
		g.cfg.HandsFree = &a.On
	case "group_hands_free":
		h, err = g.lookup(addr)
		if err != nil {
			return err
		}
		return h.approveGroupOutput(a.Code, a.On)
	}
	if g.byAddress == nil {
		c := h.configSnapshot()
		c.Sync, c.Member, c.Broadcast, c.UpdateChannel, c.Wired = g.cfg.Sync, g.cfg.Member, g.cfg.Broadcast, g.cfg.UpdateChannel, g.cfg.Wired
		g.cfg = c
		return writeConfig(c)
	}
	return writeConfig(g.cfg)
}

// Fall back to another enabled headset for the tray, without switching playback.
func (g *headsetGroup) forgetConnection(addr string) {
	g.cfg.Addresses = toggleMAC(g.cfg.Addresses, addr, false)
	if addr == g.cfg.Address && len(g.cfg.Addresses) > 0 {
		g.cfg.Address = g.cfg.Addresses[len(g.cfg.Addresses)-1]
		g.mu.Lock()
		g.current = g.byAddress[g.cfg.Address]
		g.mu.Unlock()
	}
}

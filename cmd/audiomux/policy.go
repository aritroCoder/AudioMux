package main

import (
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

// Headsets are control links on this installation. Sources are paired phones and
// computers, scoped to the headset that reported them. Neither list stores a lock.
type blocks struct {
	Headsets []string            `json:"blocked_headsets,omitempty"`
	Sources  map[string][]string `json:"blocked_sources,omitempty"`
}

func toggleMAC(list []string, mac string, on bool) []string {
	i := slices.Index(list, mac)
	if on && i < 0 {
		return append(list, mac)
	}
	if !on && i >= 0 {
		return slices.Delete(list, i, i+1)
	}
	return list
}

func (b blocks) normalized() blocks {
	var clean blocks
	for _, mac := range b.Headsets {
		if checkMAC(mac) == nil {
			clean.Headsets = toggleMAC(clean.Headsets, strings.ToUpper(mac), true)
		}
	}
	for addr, sources := range b.Sources {
		for _, mac := range sources {
			if checkMAC(addr) == nil && checkMAC(mac) == nil {
				clean.setSource(strings.ToUpper(addr), strings.ToUpper(mac), true)
			}
		}
	}
	return clean
}

func (b *blocks) setSource(addr, mac string, on bool) {
	if b.Sources == nil {
		b.Sources = make(map[string][]string)
	}
	b.Sources[addr] = toggleMAC(b.Sources[addr], mac, on)
	if len(b.Sources[addr]) == 0 {
		delete(b.Sources, addr)
	}
}

func (h *Headset) blockHeadset(address string, on bool) error {
	if err := checkMAC(address); err != nil {
		return err
	}
	address = strings.ToUpper(address)
	h.connectionMu.Lock()
	defer h.connectionMu.Unlock()
	h.mu.Lock()
	h.blocks.Headsets = toggleMAC(h.blocks.Headsets, address, on)
	stop := on && address == h.address
	if stop {
		h.enabled = false // reject even a successful in-flight dial
	}
	h.mu.Unlock()
	if stop {
		h.disconnectLocked()
	}
	return nil
}

func (h *Headset) blockSource(address, mac string, on bool) error {
	if err := checkMAC(mac); err != nil {
		return err
	}
	mac = strings.ToUpper(mac)
	h.fixMu.Lock()
	defer h.fixMu.Unlock()
	h.mu.Lock()
	if !strings.EqualFold(address, h.address) || checkMAC(address) != nil ||
		on && (h.link == nil || h.state.Status != "connected" || h.state.peripheral == nil) {
		h.mu.Unlock()
		return errors.New("connect to the headset that owns this device list first")
	}
	if on {
		switch {
		case h.hold.ID != "" && strings.EqualFold(mac, h.hold.Target):
			h.mu.Unlock()
			return h.hold.refuse()
		case mac == h.lock:
			h.mu.Unlock()
			return errors.New("unlock this device before blocking it")
		case strings.EqualFold(mac, h.local):
			h.mu.Unlock()
			return errors.New("blocking this computer would disconnect the dashboard")
		case !slices.ContainsFunc(h.state.Devices, func(d Device) bool { return d.MAC == mac }):
			h.mu.Unlock()
			return errors.New("device is no longer paired to this headset")
		}
	}
	h.blocks.setSource(h.address, mac, on)
	delete(h.disconnectAt, mac)
	l := h.link
	h.mu.Unlock()
	h.enforceBlocks(l)
	return nil
}

// A playback lock never changes connection eligibility. Caller holds mu.
func (h *Headset) sourceBlocked(mac string) bool {
	return slices.Contains(h.blocks.Sources[h.address], mac)
}

// Disconnect only explicitly blocked sources. Read the list back because an
// ACK only confirms receipt. Caller holds fixMu, never mu while waiting.
func (h *Headset) enforceBlocks(l io.ReadWriteCloser) {
	h.mu.Lock()
	if len(h.blocks.Sources[h.address]) == 0 {
		h.mu.Unlock()
		return
	}
	devices := slices.Clone(h.state.Devices)
	h.mu.Unlock()
	for _, source := range devices {
		target := source.MAC
		if !source.Connected || checkMAC(target) != nil {
			continue
		}
		h.mu.Lock()
		k := h.state.peripheral
		if l == nil || h.link != l || k == nil || !h.enabled {
			h.mu.Unlock()
			return
		}
		if !h.sourceBlocked(target) || strings.EqualFold(target, h.local) || time.Since(h.disconnectAt[target]) < lockRetry ||
			!slices.ContainsFunc(h.state.Devices, func(d Device) bool { return d.MAC == target && d.Connected }) {
			h.mu.Unlock()
			continue
		}
		if h.disconnectAt == nil {
			h.disconnectAt = make(map[string]time.Time)
		}
		h.disconnectAt[target] = time.Now()
		h.mu.Unlock()
		m, _ := deviceAction(*k, "disconnect", target)
		if !h.requestOn(l, m, 1) || !h.queryState(l, getDevices(*k), true) {
			return
		}
	}
}

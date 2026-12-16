package main

import (
	"crypto/rand"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"
)

// The Bluetooth voice channel must be opened on the computer that owns
// playback. Windows uses render-only WASAPI. The Mac requires microphone
// consent. A remote target must never cause local audio to start.
type callOutputFunc func(address string, stop <-chan struct{}, started func()) error

var runCallOutput callOutputFunc

type callOutput struct {
	Platform string `json:"platform,omitempty"`
	Enabled  bool   `json:"enabled"`
	Status   string `json:"status,omitempty"`
	Error    string `json:"error,omitempty"`
	Approval string `json:"approval,omitempty"`
	Remote   bool   `json:"remote,omitempty"`
	stop     chan struct{}
}

// Caller holds mu.
func (h *Headset) outputState() callOutput {
	out := h.calls
	if runCallOutput != nil {
		out.Platform = runtime.GOOS
	}
	out.Enabled = h.handsFree
	out.Approval = h.groupOutput.approval
	if status := h.groupOutput.remoteStatus; status != "" {
		out.Status, out.Remote = status, true
	}
	return out
}

// Invalidate callbacks before another session can start. Caller holds mu.
func (h *Headset) stopCallOutput() {
	if h.calls.stop != nil {
		close(h.calls.stop)
	}
	h.calls = callOutput{}
	if timer := h.groupOutput.timer; timer != nil {
		timer.Stop()
	}
	h.groupOutput = groupOutput{}
}

func (h *Headset) setHandsFree(on bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if runCallOutput == nil {
		return errors.New("hands-free lock is unavailable here")
	}
	h.handsFree = on
	if !on {
		h.stopCallOutput()
	} else {
		h.startLocalOutput()
	}
	return nil
}

// Caller holds mu. Only locally initiated, directly controlled locks start automatically.
func (h *Headset) startLocalOutput() {
	if h.mediaOnly {
		return
	}
	if h.handsFree && h.lock != "" && strings.EqualFold(h.lock, h.local) &&
		h.enabled && h.link != nil && !h.buds && h.state.Status == "connected" {
		h.startOutput(h.address, runCallOutput)
	}
}

// The approval token is local to this dashboard. A group member can share
// a playback lock and report its status, but cannot approve audio on our behalf.
type groupOutput struct {
	id, approval string
	remoteStatus string
	until        time.Time
	timer        *time.Timer
}

const groupOutputTimeout = 4 * time.Second

// A separate watchdog releases audio even if a Bluetooth
// operation stalls the inventory loop.
func (h *Headset) expireGroupOutput(approval string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := &h.groupOutput
	if g.approval != approval {
		return
	}
	if left := time.Until(g.until); left > 0 {
		g.timer.Reset(left)
		return
	}
	h.stopCallOutput()
}

func (h *Headset) approveGroupOutput(token string, on bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := &h.groupOutput
	if token == "" || token != g.approval || !h.handsFree || !h.enabled || !time.Now().Before(g.until) {
		return errors.New("this hands-free request has expired")
	}
	if !on {
		h.stopCallOutput()
		return nil
	}
	if g.timer == nil {
		g.timer = time.AfterFunc(time.Until(g.until), func() { h.expireGroupOutput(token) })
	}
	h.startOutput(h.address, runCallOutput)
	return nil
}

// Return only this installation's signals. Mirrored reports must never be
// echoed back as evidence that the original requester is still present.
func (h *Headset) syncOutput(view *sharedState, other lockSignal, fresh bool) lockSignal {
	h.mu.Lock()
	defer h.mu.Unlock()
	local := lockSignal{}
	g := &h.groupOutput
	g.remoteStatus = ""
	if !fresh || view == nil || view.Lock == "" || view.LockID == "" || view.Kind != "sony" || !h.enabled ||
		(h.remote == nil && (h.link == nil || h.lock != view.Lock || h.lockID != view.LockID)) {
		if g.approval != "" {
			h.stopCallOutput()
		}
		return local
	}
	local.ID = view.LockID
	direct := h.remote == nil && !h.mediaOnly
	local.Request = direct || h.remote != nil && h.requestID == local.ID
	here := strings.EqualFold(view.Lock, h.local)
	eligible := !direct && (local.Request || other.Request) && here && h.handsFree && runCallOutput != nil &&
		slices.ContainsFunc(view.Devices, func(d Device) bool { return d.Connected && strings.EqualFold(d.MAC, h.local) })
	if g.approval != "" && (!eligible || g.id != local.ID || !time.Now().Before(g.until)) {
		h.stopCallOutput()
	}
	if eligible {
		if g.approval == "" {
			g.id, g.approval = local.ID, rand.Text()
		}
		g.until = time.Now().Add(groupOutputTimeout)
	}
	if !here {
		if other.Active {
			g.remoteStatus = "active"
		} else if other.Available {
			g.remoteStatus = "available"
		}
	}
	local.Available = eligible
	local.Active = here && h.calls.Status == "active"
	return local
}

func (h *Headset) startOutput(address string, run callOutputFunc) {
	if run == nil || h.calls.stop != nil {
		return
	}
	stop := make(chan struct{})
	h.calls = callOutput{Status: "starting", stop: stop}
	go func() {
		err := run(address, stop, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.calls.stop == stop {
				h.calls.Status = "active"
			}
		})
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.calls.stop == stop {
			h.calls = callOutput{Status: "failed", Error: "The hands-free stream closed"}
			if err != nil {
				h.calls.Error = err.Error()
			}
		}
	}()
}

// Core Audio appends an input suffix to the Bluetooth address. An unfamiliar
// UID must fail closed even if the device has the same human-readable name.
func matchesInputUID(uid, address string) bool {
	if checkMAC(address) != nil {
		return false
	}
	id := strings.ToUpper(strings.TrimSuffix(strings.ToLower(uid), ":input"))
	return strings.ReplaceAll(id, "-", ":") == strings.ToUpper(address)
}

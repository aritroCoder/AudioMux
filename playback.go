package main

import (
	"errors"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// The source is an explicit playback endpoint. Never follow a default
// device change: that could capture unrelated audio or create a feedback loop.
type playbackDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type playbackState struct {
	Platform string            `json:"platform"`
	Mix      mixSettings       `json:"mix"`
	Source   string            `json:"source"`
	Error    string            `json:"error,omitempty"`
	Outputs  map[string]string `json:"outputs,omitempty"` // headset address -> status
}

type playbackBackend interface {
	devices() ([]playbackDevice, error)
	output(address string) (string, error)
	init() (func(), error)
	capture(id string) (captureStream, error)
	render(id string, rate int) (renderStream, error)
}

type captureStream interface {
	rate() int
	read(func([]float32)) error
	close()
}

type renderStream interface {
	write(*sampleQueue) error
	close()
}

var systemPlayback playbackBackend

type playbackRouter struct {
	mix     mixSettings
	changed chan struct{}
	backend playbackBackend
	mu      sync.Mutex
	state   playbackState
	stop    chan struct{}
	done    chan struct{}
}

func (r *playbackRouter) snapshot() *playbackState {
	if r.backend == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.state
	s.Mix, s.Platform = r.mix, runtime.GOOS
	return &s // the worker publishes a fresh output map on each update
}

func (r *playbackRouter) publish(s playbackState) {
	r.mu.Lock()
	r.state = s
	r.mu.Unlock()
}

// Serialized with other configuration edits and shutdown by headsetGroup.edit.
func (g *headsetGroup) route(source string) {
	r := &g.playback
	if r.stop != nil {
		close(r.stop)
		<-r.done
		r.stop = nil
	}
	r.publish(playbackState{Source: source})
	if source == "" || r.backend == nil {
		return
	}
	r.stop, r.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(r.done)
		r.run(source, g.all)
	}()
}

func (g *headsetGroup) setPlayback(source string) error {
	r := &g.playback
	if r.backend == nil {
		return errors.New("playback sharing is unavailable here")
	}
	if source != "" {
		list, err := r.backend.devices()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(list, func(d playbackDevice) bool { return d.ID == source }) {
			return errors.New("select an active playback device")
		}
	}
	c := g.cfg
	c.Playback = source
	err := writeConfig(c)
	if err == nil || source == "" {
		// Always honor Stop, even if the preferences file cannot be written.
		g.cfg = c
		g.route(source)
	}
	return err
}

type playbackSink struct {
	id     string
	stream renderStream
	queue  sampleQueue
	owner  *Headset
}

func (h *Headset) playbackTarget() (string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.enabled && h.remote != nil {
		if lock := h.remote.view.Lock; lock != "" && lock != h.local {
			return h.address, "Locked to another source"
		}
		return h.address, ""
	}
	if !h.enabled || h.link == nil || h.state.Status != "connected" {
		return "", ""
	}
	if h.lock != "" && h.lock != h.local {
		return h.address, "Locked to another source"
	}
	return h.address, ""
}

type playbackSession struct {
	mix       mixSettings
	backend   playbackBackend
	source    string
	input     captureStream
	sinks     map[string]*playbackSink
	lastAudio time.Time
}

func (s *playbackSession) close() {
	for addr, sink := range s.sinks {
		sink.stream.close()
		delete(s.sinks, addr)
	}
	if s.input != nil {
		s.input.close()
		s.input = nil
	}
}

// Reconcile membership independently of dashboard polling, including while
// minimized to the tray. Never send a loopback stream back to its own output.
func (s *playbackSession) reconcile(headsets []*Headset) playbackState {
	st := playbackState{Source: s.source, Outputs: map[string]string{}}
	wanted := map[string]string{}
	owners := map[string]*Headset{}
	for _, h := range headsets {
		addr, reason := h.playbackTarget()
		if addr == "" {
			continue
		}
		if reason != "" {
			st.Outputs[addr] = reason
			continue
		}
		// Running streams report device loss. Avoid rescanning the system
		// device list on the audio thread for healthy outputs.
		if sink := s.sinks[addr]; sink != nil {
			wanted[addr], owners[addr] = sink.id, h
			continue
		}
		id, err := s.backend.output(addr)
		if err != nil {
			st.Outputs[addr] = err.Error()
			continue
		}
		if strings.EqualFold(id, s.source) {
			st.Outputs[addr] = "Direct"
			continue
		}
		wanted[addr], owners[addr] = id, h
	}
	// A physical source always plays directly under OS control. Mixer
	// policies apply only to streams we render ourselves.
	var candidates []string
	directPreferred := st.Outputs[s.mix.Target] == "Direct"
	for addr := range wanted {
		level := s.mix.level(addr)
		if s.mix.Mode == "private" && !level.Include || s.mix.Mode == "solo" && addr != s.mix.Target && (!s.mix.Fallback || !level.Include) {
			st.Outputs[addr] = "Excluded"
			delete(wanted, addr)
			continue
		}
		candidates = append(candidates, addr)
	}
	sort.Strings(candidates)
	if s.mix.Mode == "solo" {
		// Prefer the primary, but keep eligible backups on standby even
		// when its OS endpoint exists and fails to open.
		if i := slices.Index(candidates, s.mix.Target); i > 0 {
			copy(candidates[1:i+1], candidates[:i])
			candidates[0] = s.mix.Target
		}
		if directPreferred {
			for _, addr := range candidates {
				delete(wanted, addr)
				st.Outputs[addr] = "Standby"
			}
		}
	}
	for addr, sink := range s.sinks {
		level := s.mix.level(addr)
		sink.queue.level.Volume = level.Volume
		if wanted[addr] != sink.id || sink.queue.level.Delay != level.Delay {
			sink.stream.close()
			delete(s.sinks, addr)
		}
	}
	if len(wanted) == 0 {
		s.close()
		return st
	}
	if s.input == nil {
		input, err := s.backend.capture(s.source)
		if err != nil {
			st.Error = err.Error()
			return st
		}
		s.input = input
	}
	soloActive := false
	for _, addr := range candidates {
		if soloActive {
			if sink := s.sinks[addr]; sink != nil {
				sink.stream.close()
				delete(s.sinks, addr)
			}
			st.Outputs[addr] = "Standby"
			continue
		}
		id := wanted[addr]
		if s.sinks[addr] == nil {
			stream, err := s.backend.render(id, s.input.rate())
			if err != nil {
				st.Outputs[addr] = err.Error()
				continue
			}
			s.sinks[addr] = &playbackSink{id, stream, newSampleQueue(s.input.rate(), s.mix.level(addr)), owners[addr]}
		}
		st.Outputs[addr] = "Routed"
		soloActive = s.mix.Mode == "solo"
	}
	if len(s.sinks) == 0 {
		s.close()
	}
	return st
}

func (s *playbackSession) pump() (bool, error) {
	now := time.Now()
	err := s.input.read(func(samples []float32) {
		// Some hosts stop emitting packets during silence. Prime the delay
		// again for a new playback burst once the prior tail has drained.
		for _, sink := range s.sinks {
			q := &sink.queue
			if !s.lastAudio.IsZero() && now.Sub(s.lastAudio) > time.Duration(150+q.level.Delay)*time.Millisecond {
				*q = newSampleQueue(q.hz, q.level)
			}
			q.push(samples)
		}
		s.lastAudio = now
	})
	if err != nil {
		s.close()
		return true, err
	}
	changed := false
	for addr, sink := range s.sinks {
		// Respond to a block, disconnect or remote lock before the next write.
		current, reason := sink.owner.playbackTarget()
		if current != addr || reason != "" || sink.stream.write(&sink.queue) != nil {
			sink.stream.close()
			delete(s.sinks, addr)
			changed = true
		}
	}
	return changed, nil
}

func (r *playbackRouter) run(source string, all func() []*Headset) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	release, err := r.backend.init()
	if err != nil {
		r.publish(playbackState{Source: source, Error: err.Error()})
		return
	}
	defer release()
	s := playbackSession{backend: r.backend, source: source, sinks: map[string]*playbackSink{}}
	defer s.close()
	check := time.NewTicker(time.Second)
	defer check.Stop()
	pump := time.NewTicker(5 * time.Millisecond)
	defer pump.Stop()
	var tick <-chan time.Time
	refresh := func() {
		r.mu.Lock()
		s.mix = r.mix
		r.mu.Unlock()
		r.publish(s.reconcile(all()))
		tick = nil
		if s.input != nil {
			tick = pump.C
		}
	}
	refresh()
	for {
		select {
		case <-r.stop:
			return
		case <-r.changed:
			refresh()
		case <-check.C:
			refresh()
		case <-tick:
			if changed, err := s.pump(); err != nil {
				tick = nil
				r.publish(playbackState{Source: source, Error: err.Error()})
			} else if changed && len(s.sinks) == 0 {
				// Retry failed outputs on the regular membership tick. Never
				// spin on a broken driver or keep reading without listeners.
				s.close()
				tick = nil
			}
		}
	}
}

type appRoute struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Output string `json:"output"`
}
type appRoutes struct {
	Apps    []appRoute       `json:"apps"`
	Outputs []playbackDevice `json:"outputs"`
}
type appRouting interface {
	apps() (appRoutes, error)
	move(string, string) error
}

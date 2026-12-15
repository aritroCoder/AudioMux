package main

import (
	"errors"
	"maps"
	"runtime"
	"slices"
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
	Capture  string            `json:"capture,omitempty"` // chosen source, captured only while broadcasting
	Source   string            `json:"source"`
	Error    string            `json:"error,omitempty"`
	Outputs  map[string]string `json:"outputs,omitempty"` // audio device address -> status
}

type playbackBackend interface {
	devices() ([]playbackDevice, error)
	output(address string) (string, error)
	init(capture bool) (func(), error)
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

// One worker captures this computer's group. Others play groups received
// from other members. Each owns an audio thread and its own outputs.
type playbackRouter struct {
	mix     mixSettings
	capture string
	changed chan struct{} // wakes the capture worker
	backend playbackBackend
	hub     audioHub
	mu      sync.Mutex
	// Replaced under headsetGroup.edit and mu, read under either.
	local  *routeWorker
	remote map[string]*routeWorker // group ID -> received stream
}

type routeWorker struct {
	source  string
	input   *netInput // nil for local capture
	changed chan struct{}
	stop    chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	targets []routeTarget
	state   playbackState
}

type routeTarget struct {
	address string
	owner   *Headset // nil for audio devices without a control link
}

func (w *routeWorker) publish(s playbackState) {
	w.mu.Lock()
	w.state = s
	w.mu.Unlock()
}

func (w *routeWorker) setTargets(targets []routeTarget) {
	w.mu.Lock()
	changed := !slices.Equal(w.targets, targets)
	w.targets = targets
	w.mu.Unlock()
	if changed {
		poke(w.changed)
	}
}

func (r *playbackRouter) snapshot() *playbackState {
	if r.backend == nil {
		return nil
	}
	r.mu.Lock()
	s := playbackState{Mix: r.mix, Platform: runtime.GOOS, Capture: r.capture}
	local, remote := r.local, slices.Collect(maps.Values(r.remote))
	r.mu.Unlock()
	if local != nil {
		local.mu.Lock()
		s.Source, s.Error, s.Outputs = local.source, local.state.Error, local.state.Outputs
		local.mu.Unlock()
	}
	for _, w := range remote {
		w.mu.Lock()
		if len(w.state.Outputs) > 0 {
			s.Outputs = maps.Clone(s.Outputs)
			if s.Outputs == nil {
				s.Outputs = map[string]string{}
			}
			maps.Copy(s.Outputs, w.state.Outputs)
		}
		w.mu.Unlock()
	}
	return &s // workers publish a fresh output map on each update
}

func (r *playbackRouter) start(w *routeWorker) {
	w.stop, w.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(w.done)
		r.run(w)
	}()
}

func (w *routeWorker) halt() {
	if w != nil {
		close(w.stop)
		<-w.done
	}
}

func (r *playbackRouter) pokeAll() {
	poke(r.changed)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.remote {
		poke(w.changed)
	}
}

// Serialized with other configuration edits and shutdown by headsetGroup.edit.
func (g *headsetGroup) route(source string) {
	r := &g.playback
	r.mu.Lock()
	old := r.local
	r.local = nil
	r.mu.Unlock()
	old.halt()
	if source == "" || r.backend == nil {
		return
	}
	w := &routeWorker{source: source, changed: r.changed, state: playbackState{Source: source}}
	r.mu.Lock()
	r.local = w
	remote := slices.Collect(maps.Values(r.remote))
	r.mu.Unlock()
	// Close received outputs before capturing: one may be the new capture endpoint.
	for _, rw := range remote {
		rw.halt()
		r.start(rw)
	}
	r.start(w)
}

// Capture only while this computer broadcasts an active group. Caller holds edit.
func (g *headsetGroup) steer(source string, targets []routeTarget) {
	r := &g.playback
	if r.backend == nil {
		return
	}
	if r.local == nil || source != r.local.source {
		g.route(source)
	}
	if r.local != nil {
		r.local.setTargets(targets)
	}
}

type receiveSpec struct {
	input   *netInput
	targets []routeTarget
}

// Play groups streamed from other members. Caller holds edit.
func (g *headsetGroup) receive(specs map[string]receiveSpec) {
	r := &g.playback
	if r.backend == nil {
		return
	}
	for id, w := range r.remote {
		if spec, ok := specs[id]; !ok || spec.input != w.input {
			r.mu.Lock()
			delete(r.remote, id)
			r.mu.Unlock()
			w.halt()
		}
	}
	for id, spec := range specs {
		if w := r.remote[id]; w != nil {
			w.setTargets(spec.targets)
			continue
		}
		w := &routeWorker{input: spec.input, changed: make(chan struct{}, 1), targets: spec.targets}
		r.mu.Lock()
		if r.remote == nil {
			r.remote = map[string]*routeWorker{}
		}
		r.remote[id] = w
		r.mu.Unlock()
		r.start(w)
	}
}

// The chosen source is saved but stays idle until a group plays it.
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
		// Always honor clearing the source, even if the preferences file cannot be written.
		g.cfg = c
		if source != "" && r.local != nil && source == r.local.source {
			g.route("") // saving the running source again is a retry: the next reconcile restarts it
		}
		r.mu.Lock()
		r.capture = source
		r.mu.Unlock()
		g.wakeGroups()
	}
	return err
}

type playbackSink struct {
	id     string
	stream renderStream
	queue  sampleQueue
	owner  *Headset
}

// A headset locked to another computer must not receive our copy.
func (h *Headset) heldElsewhere() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	lock := h.lock
	if h.enabled && h.remote != nil {
		lock = h.remote.view.Lock
	}
	return lock != "" && !strings.EqualFold(lock, h.local)
}

type playbackSession struct {
	mix       mixSettings
	backend   playbackBackend
	source    string
	remote    *netInput // plays a stream from another member instead of capturing
	hub       *audioHub // other members listening to this capture
	input     captureStream
	sinks     map[string]*playbackSink
	lastAudio time.Time
}

// Network streams need a jitter buffer on top of the user's delay.
const streamLatency = 120

func (s *playbackSession) level(addr string) mixLevel {
	v := s.mix.level(addr)
	if s.remote != nil {
		v.Delay += streamLatency
	}
	return v
}

// Keep capturing for remote listeners even without local outputs.
func (s *playbackSession) listened() bool { return s.hub != nil && s.hub.active() }

func (s *playbackSession) open() (captureStream, error) {
	if s.remote == nil {
		return s.backend.capture(s.source)
	}
	if !s.remote.alive() {
		return nil, errors.New("Waiting for audio")
	}
	return s.remote, nil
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
func (s *playbackSession) reconcile(targets []routeTarget) playbackState {
	st := playbackState{Source: s.source, Outputs: map[string]string{}}
	wanted := map[string]string{}
	owners := map[string]*Headset{}
	for _, t := range targets {
		addr := t.address
		if t.owner.heldElsewhere() {
			st.Outputs[addr] = "Locked to another source"
			continue
		}
		// Running streams report device loss. Avoid rescanning the system
		// device list on the audio thread for healthy outputs.
		if sink := s.sinks[addr]; sink != nil && !strings.EqualFold(sink.id, s.source) {
			wanted[addr], owners[addr] = sink.id, t.owner
			continue
		}
		id, err := s.backend.output(addr)
		if err != nil {
			st.Outputs[addr] = err.Error()
			continue
		}
		if strings.EqualFold(id, s.source) && s.remote != nil {
			// Another group's audio would leak into this computer's capture.
			st.Outputs[addr] = "Used as this computer's capture source"
			continue
		}
		if strings.EqualFold(id, s.source) {
			// A physical source always plays directly under OS control.
			st.Outputs[addr] = "Direct"
			continue
		}
		wanted[addr], owners[addr] = id, t.owner
	}
	candidates := slices.Sorted(maps.Keys(wanted))
	for addr, sink := range s.sinks {
		level := s.level(addr)
		sink.queue.level.Volume = level.Volume
		if wanted[addr] != sink.id || sink.queue.level.Delay != level.Delay {
			sink.stream.close()
			delete(s.sinks, addr)
		}
	}
	if len(wanted) == 0 && !s.listened() {
		s.close()
		return st
	}
	if s.input == nil {
		input, err := s.open()
		if err != nil {
			st.Error = err.Error()
			if s.remote != nil {
				for addr := range wanted {
					st.Outputs[addr] = st.Error
				}
			}
			return st
		}
		s.input = input
	}
	for _, addr := range candidates {
		id := wanted[addr]
		if s.sinks[addr] == nil {
			stream, err := s.backend.render(id, s.input.rate())
			if err != nil {
				st.Outputs[addr] = err.Error()
				continue
			}
			s.sinks[addr] = &playbackSink{id, stream, newSampleQueue(s.input.rate(), s.level(addr)), owners[addr]}
		}
		st.Outputs[addr] = "Routed"
	}
	if len(s.sinks) == 0 && !s.listened() {
		s.close()
	}
	return st
}

func (s *playbackSession) pump() (bool, error) {
	now := time.Now()
	err := s.input.read(func(samples []float32) {
		if s.hub != nil {
			s.hub.publish(samples, s.input.rate())
		}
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
		// Respond to a remote lock before the next write.
		if sink.owner.heldElsewhere() || sink.stream.write(&sink.queue) != nil {
			sink.stream.close()
			delete(s.sinks, addr)
			changed = true
		}
	}
	return changed, nil
}

func (r *playbackRouter) run(w *routeWorker) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	release, err := r.backend.init(w.input == nil)
	if err != nil {
		w.publish(playbackState{Source: w.source, Error: err.Error()})
		return
	}
	defer release()
	s := playbackSession{backend: r.backend, source: w.source, remote: w.input, sinks: map[string]*playbackSink{}}
	if w.input == nil {
		s.hub = &r.hub
	}
	defer s.close()
	check := time.NewTicker(time.Second)
	defer check.Stop()
	pump := time.NewTicker(5 * time.Millisecond)
	defer pump.Stop()
	var tick <-chan time.Time
	refresh := func() {
		w.mu.Lock()
		targets := w.targets
		w.mu.Unlock()
		r.mu.Lock()
		s.mix = r.mix
		if w.input != nil {
			s.source = ""
			if r.local != nil {
				s.source = r.local.source
			}
		}
		r.mu.Unlock()
		w.publish(s.reconcile(targets))
		tick = nil
		if s.input != nil {
			tick = pump.C
		}
	}
	refresh()
	for {
		select {
		case <-w.stop:
			return
		case <-w.changed:
			refresh()
		case <-check.C:
			refresh()
			if s.hub != nil {
				s.hub.ping()
			}
		case <-tick:
			if changed, err := s.pump(); err != nil {
				tick = nil
				st := playbackState{Source: w.source, Error: err.Error(), Outputs: map[string]string{}}
				if w.input != nil {
					w.mu.Lock()
					for _, t := range w.targets {
						st.Outputs[t.address] = "Waiting for audio"
					}
					w.mu.Unlock()
				}
				w.publish(st)
			} else if changed && len(s.sinks) == 0 && !s.listened() {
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

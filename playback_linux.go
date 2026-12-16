//go:build !android

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// PipeWire's Pulse server and PulseAudio both implement this protocol.
// A private monitor on the named sink is the only recording source.
type linuxPlayback struct{}

func init() { systemPlayback = linuxPlayback{} }

const virtualSink = "audiomux"

func pulseCommand(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pactl", args...).Output()
	if err != nil {
		return nil, errors.New("check that PipeWire-Pulse or PulseAudio is running and pactl is installed")
	}
	return out, nil
}

type pulseSink struct {
	Index       uint32          `json:"index"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Monitor     string          `json:"monitor_source"`
	Owner       json.RawMessage `json:"owner_module"`
	Properties  map[string]any  `json:"properties"`
	ActivePort  string          `json:"active_port"`
}

func pulseSinks() ([]pulseSink, error) {
	data, err := pulseCommand("--format=json", "list", "sinks")
	if err != nil {
		return nil, err
	}
	var sinks []pulseSink
	err = json.Unmarshal(data, &sinks)
	return sinks, err
}
func (linuxPlayback) devices() ([]playbackDevice, error) {
	if _, err := pulseSinks(); err != nil {
		return nil, err
	}
	return []playbackDevice{{virtualSink, appName + " · Virtual output"}}, nil
}

func (linuxPlayback) output(address string) (string, error) {
	sinks, err := pulseSinks()
	if err != nil {
		return "", err
	}
	mac := strings.ReplaceAll(strings.ToLower(address), ":", "_")
	for _, s := range sinks {
		name := strings.ToLower(s.Name)
		if name == "bluez_sink."+mac+".a2dp_sink" || name == "bluez_output."+mac || strings.HasPrefix(name, "bluez_output."+mac+".") {
			if !strings.Contains(name, "headset") && !strings.Contains(name, "handsfree") {
				return s.Name, nil
			}
		}
	}
	return "", errors.New("Waiting for Bluetooth stereo output")
}

// USB headsets, and a sound card's sink while its headphone port is active.
// That sink plays the speakers again once the headphones are unplugged.
func (linuxPlayback) wired() ([]wiredOutput, error) {
	sinks, err := pulseSinks()
	if err != nil {
		return nil, err
	}
	var list []wiredOutput
	for _, s := range sinks {
		prop := func(key string) string { v, _ := s.Properties[key].(string); return v }
		if s.Name == virtualSink || strings.HasPrefix(s.Name, "bluez_") || prop("device.bus") == "bluetooth" {
			continue
		}
		form := prop("device.form_factor")
		if prop("device.bus") == "usb" || form == "headset" || form == "headphone" || strings.Contains(strings.ToLower(s.ActivePort), "headphone") {
			list = append(list, wiredOutput{s.Name, s.Description, s.Name})
		}
	}
	return list, nil
}

func (linuxPlayback) init(capture bool) (func(), error) {
	if err := loadPulse(); err != nil || !capture {
		return func() {}, err
	}
	sinks, err := pulseSinks()
	if err != nil {
		return nil, err
	}
	for _, s := range sinks {
		if s.Name == virtualSink {
			return nil, errors.New("an AudioMux sink already exists in this audio session")
		}
	}
	out, err := pulseCommand("load-module", "module-null-sink", "sink_name="+virtualSink, "sink_properties=device.description="+appName, "rate=48000", "channels=2")
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(out))
	if _, err = strconv.ParseUint(token, 10, 32); err != nil {
		return nil, err
	}
	return func() {
		// Module numbers can be reused after a sound server restart.
		current, _ := pulseSinks()
		for _, s := range current {
			if s.Name == virtualSink && strings.Trim(string(s.Owner), "\"") == token {
				pulseCommand("unload-module", token)
			}
		}
	}, nil
}

func (linuxPlayback) capture(id string) (captureStream, error) {
	if id != virtualSink {
		return nil, errors.New("unknown virtual sink")
	}
	return openPulse(virtualSink+".monitor", true)
}
func (linuxPlayback) render(id string, rate int) (renderStream, error) {
	if rate != 48000 {
		return nil, errors.New("invalid PulseAudio sampling rate")
	}
	return openPulse(id, false)
}

type pulseSpec struct {
	Format, Rate uint32
	Channels     uint8
}
type pulseAttr struct{ Max, Target, Prebuf, MinReq, Fragment uint32 }

var pa struct {
	loopNew          func() uintptr
	loopFree         func(uintptr)
	loopAPI          func(uintptr) uintptr
	iterate          func(uintptr, int32, uintptr) int32
	contextNew       func(uintptr, string) uintptr
	connect          func(uintptr, uintptr, uint32, uintptr) int32
	contextState     func(uintptr) int32
	disconnect       func(uintptr)
	unref            func(uintptr)
	streamNew        func(uintptr, string, *pulseSpec, uintptr) uintptr
	record           func(uintptr, string, *pulseAttr, uint32) int32
	play             func(uintptr, string, *pulseAttr, uint32, uintptr, uintptr) int32
	streamState      func(uintptr) int32
	streamDisconnect func(uintptr) int32
	streamUnref      func(uintptr)
	peek             func(uintptr, *unsafe.Pointer, *uintptr) int32
	drop             func(uintptr) int32
	writable         func(uintptr) uintptr
	write            func(uintptr, *float32, uintptr, uintptr, int64, int32) int32
}

var loadPulse = sync.OnceValue(func() error {
	lib, err := purego.Dlopen("libpulse.so.0", purego.RTLD_LOCAL|purego.RTLD_NOW)
	if err != nil {
		return err
	}
	for name, fn := range map[string]any{
		"mainloop_new": &pa.loopNew, "mainloop_free": &pa.loopFree, "mainloop_get_api": &pa.loopAPI, "mainloop_iterate": &pa.iterate,
		"context_new": &pa.contextNew, "context_connect": &pa.connect, "context_get_state": &pa.contextState, "context_disconnect": &pa.disconnect, "context_unref": &pa.unref,
		"stream_new": &pa.streamNew, "stream_connect_record": &pa.record, "stream_connect_playback": &pa.play, "stream_get_state": &pa.streamState,
		"stream_disconnect": &pa.streamDisconnect, "stream_unref": &pa.streamUnref, "stream_peek": &pa.peek, "stream_drop": &pa.drop,
		"stream_writable_size": &pa.writable, "stream_write": &pa.write,
	} {
		symbol, err := purego.Dlsym(lib, "pa_"+name)
		if err != nil {
			return err
		}
		purego.RegisterFunc(fn, symbol)
	}
	return nil
})

type pulseStream struct {
	loop, ctx, stream uintptr
	scratch           [2048]float32
	capacity          int
}

func (p *pulseStream) close() {
	if p.stream != 0 {
		pa.streamDisconnect(p.stream)
		pa.streamUnref(p.stream)
	}
	if p.ctx != 0 {
		pa.disconnect(p.ctx)
		pa.unref(p.ctx)
	}
	if p.loop != 0 {
		pa.loopFree(p.loop)
	}
}
func (p *pulseStream) wait(state func(uintptr) int32, obj uintptr, ready int32) bool {
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); {
		if pa.iterate(p.loop, 0, 0) < 0 {
			return false
		}
		if s := state(obj); s >= ready {
			return s == ready
		}
		time.Sleep(time.Millisecond)
	}
	return false
}
func openPulse(name string, record bool) (*pulseStream, error) {
	p := &pulseStream{loop: pa.loopNew()}
	fail := func() (*pulseStream, error) {
		p.close()
		return nil, fmt.Errorf("could not open %s on the audio server", name)
	}
	if p.loop == 0 {
		return fail()
	}
	p.ctx = pa.contextNew(pa.loopAPI(p.loop), appID)
	if p.ctx == 0 || pa.connect(p.ctx, 0, 1, 0) < 0 || !p.wait(pa.contextState, p.ctx, 4) {
		return fail()
	}
	spec := pulseSpec{5, 48000, 2} // PA_SAMPLE_FLOAT32LE
	p.stream = pa.streamNew(p.ctx, "Shared playback", &spec, 0)
	if p.stream == 0 {
		return fail()
	}
	// DONT_MOVE prevents unplugged headsets from spilling private sound onto
	// speakers. ADJUST_LATENCY asks the server to include device buffering.
	const flags = 0x0200 | 0x2000
	const ms = 48 * 8
	attr := pulseAttr{100 * ms, 40 * ms, 10 * ms, 5 * ms, 5 * ms}
	var ret int32
	if record {
		ret = pa.record(p.stream, name, &attr, flags)
	} else {
		ret = pa.play(p.stream, name, &attr, flags, 0, 0)
	}
	if ret < 0 || !p.wait(pa.streamState, p.stream, 2) {
		return fail()
	}
	return p, nil
}
func (p *pulseStream) rate() int { return 48000 }
func (p *pulseStream) poll() error {
	// One dispatch can consume just a control message. Drain all ready
	// events before inspecting the buffers, especially on PipeWire.
	for range 32 {
		n := pa.iterate(p.loop, 0, 0)
		if n < 0 || pa.streamState(p.stream) != 2 {
			return errors.New("audio stream disconnected")
		}
		if n == 0 {
			break
		}
	}
	return nil
}
func (p *pulseStream) read(push func([]float32)) error {
	if err := p.poll(); err != nil {
		return err
	}
	for range 32 {
		var ptr unsafe.Pointer
		var n uintptr
		if pa.peek(p.stream, &ptr, &n) < 0 {
			return errors.New("could not read the virtual output")
		}
		if n == 0 {
			return nil
		}
		if n%8 != 0 || n > 48000*8 {
			return errors.New("invalid stereo packet")
		}
		if ptr != nil {
			push(unsafe.Slice((*float32)(ptr), n/4))
		} else {
			push(make([]float32, n/4))
		}
		if pa.drop(p.stream) < 0 {
			return errors.New("audio server disconnected")
		}
	}
	return nil
}
func (p *pulseStream) write(q *sampleQueue) error {
	if err := p.poll(); err != nil {
		return err
	}
	room := pa.writable(p.stream)
	if room == ^uintptr(0) {
		return errors.New("audio output closed")
	}
	frames := int(room / 8)
	p.capacity = max(p.capacity, frames)
	n := q.frames(min(frames, len(p.scratch)/2), p.capacity-frames)
	if n > 0 {
		q.pull(p.scratch[:2*n])
		if pa.write(p.stream, &p.scratch[0], uintptr(n*8), 0, 0, 0) < 0 {
			return errors.New("audio output failed")
		}
	}
	return nil
}

// Pulse stream indices are valid only for the current audio server session.
// Validate the app identity again on submission, never restore a numeric index.
func (linuxPlayback) apps() (appRoutes, error) {
	routes := appRoutes{Apps: []appRoute{}, Outputs: []playbackDevice{}}
	sinks, err := pulseSinks()
	if err != nil {
		return routes, err
	}
	outputs := map[uint32]string{}
	for _, s := range sinks {
		outputs[s.Index] = s.Name
		routes.Outputs = append(routes.Outputs, playbackDevice{s.Name, s.Description})
	}
	data, err := pulseCommand("--format=json", "list", "sink-inputs")
	if err != nil {
		return routes, err
	}
	var inputs []struct {
		Index      uint32         `json:"index"`
		Sink       uint32         `json:"sink"`
		Properties map[string]any `json:"properties"`
	}
	if err = json.Unmarshal(data, &inputs); err != nil {
		return routes, err
	}
	for _, input := range inputs {
		name, _ := input.Properties["application.name"].(string)
		if name == "" || name == appID || outputs[input.Sink] == "" {
			continue
		}
		id := fmt.Sprintf("%d:%v:%s", input.Index, input.Properties["application.process.id"], name)
		routes.Apps = append(routes.Apps, appRoute{id, name, outputs[input.Sink]})
	}
	return routes, nil
}

func (l linuxPlayback) move(id, destination string) error {
	routes, err := l.apps()
	if err != nil {
		return err
	}
	for _, a := range routes.Apps {
		if a.ID != id {
			continue
		}
		for _, d := range routes.Outputs {
			if d.ID == destination && !strings.HasPrefix(d.ID, "-") {
				index, _, _ := strings.Cut(a.ID, ":")
				_, err = pulseCommand("move-sink-input", index, d.ID)
				return err
			}
		}
	}
	return errors.New("app or output changed, refresh the streams")
}

//go:build !android

package main

import (
	"errors"
	"slices"
	"testing"
	"time"
)

type testMix struct {
	input   *testInput
	outputs map[string]*testOutput
	plugged []wiredOutput
}

func (*testMix) devices() ([]playbackDevice, error) {
	return []playbackDevice{{"virtual", "Cable"}, {"sony", "Headphones"}}, nil
}
func (m *testMix) wired() ([]wiredOutput, error) { return m.plugged, nil }
func (*testMix) init(bool) (func(), error)       { return func() {}, nil }
func (*testMix) output(address string) (string, error) {
	if address == deskSony {
		return "sony", nil
	}
	return "buds", nil
}
func (m *testMix) capture(id string) (captureStream, error) {
	if id != "virtual" && id != "sony" {
		return nil, errors.New("missing source")
	}
	m.input = &testInput{}
	return m.input, nil
}
func (m *testMix) render(id string, hz int) (renderStream, error) {
	if hz != 48000 {
		return nil, errors.New("wrong input rate")
	}
	if m.outputs == nil {
		m.outputs = map[string]*testOutput{}
	}
	o := &testOutput{}
	m.outputs[id] = o
	return o, nil
}

type testInput struct {
	closed bool
	failed bool
}

func (*testInput) rate() int { return 48000 }
func (i *testInput) read(push func([]float32)) error {
	if i.failed {
		return errors.New("source lost")
	}
	frames := []float32{0.25, -0.5, 0.5, -0.25}
	push(frames)
	clear(frames) // borrowed memory, just like a released WASAPI packet
	return nil
}
func (i *testInput) close() { i.closed = true }

type testOutput struct {
	samples        []float32
	closed, failed bool
}

func (o *testOutput) write(q *sampleQueue) error {
	if o.failed {
		return errors.New("device lost")
	}
	o.samples = append(o.samples, q.data...)
	q.data = q.data[:0]
	return nil
}
func (o *testOutput) close() { o.closed = true }

func testPlayer(addr string) *Headset {
	return &Headset{address: addr, local: laptop, enabled: true, state: State{Status: "connected"}, link: &fakeHeadset{}}
}

func TestPlaybackFanOutAndRejoin(t *testing.T) {
	m := &testMix{}
	s := playbackSession{backend: m, source: "virtual", sinks: map[string]*playbackSink{}}
	defer s.close()
	a, b := testPlayer(deskSony), testPlayer(deskBuds)
	peers := targets(a, b)
	st := s.reconcile(peers)
	if len(st.Outputs) != 2 {
		t.Fatal(st)
	}
	if changed, err := s.pump(); changed || err != nil {
		t.Fatal(changed, err)
	}
	want := []float32{0.25, -0.5, 0.5, -0.25}
	sony, buds := m.outputs["sony"], m.outputs["buds"]
	if !slices.Equal(sony.samples, want) || !slices.Equal(buds.samples, want) {
		t.Fatal("stereo samples lost")
	}
	buds.failed = true
	if changed, err := s.pump(); !changed || err != nil || !buds.closed || sony.closed || len(sony.samples) != 8 {
		t.Fatal("one dropped sink interrupted both")
	}
	s.reconcile(peers)
	if m.outputs["buds"] == buds || m.outputs["sony"] != sony {
		t.Fatal("did not reopen just the missing device")
	}
	a.lock = phone
	m.outputs["buds"].failed = true
	s.pump()
	if !sony.closed || !m.outputs["buds"].closed || len(sony.samples) != 8 {
		t.Fatal("kept writing after remote lock or device loss")
	}
	s.reconcile(targets(a))
	if !m.input.closed {
		t.Fatal("loopback ran without recipients")
	}
	a.lock = laptop
	s.reconcile(peers)
	m.input.failed = true
	if _, err := s.pump(); err == nil || !m.input.closed || !m.outputs["sony"].closed {
		t.Fatal("missing source not released")
	}
	s.reconcile(peers)
	if m.input.closed || m.outputs["sony"].closed {
		t.Fatal("reconnect failed")
	}
}

func TestPlaybackDirectSourceNoFeedback(t *testing.T) {
	m := &testMix{}
	s := playbackSession{backend: m, source: "sony", sinks: map[string]*playbackSink{}}
	defer s.close()
	a, b := testPlayer(deskSony), testPlayer(deskBuds)
	s.reconcile(targets(a))
	if m.input != nil {
		t.Fatal("unnecessary capture")
	}
	st := s.reconcile(targets(a, b))
	if st.Outputs[deskSony] != "Direct" || m.outputs["sony"] != nil || m.outputs["buds"] == nil {
		t.Fatal("feedback path", st)
	}
}

// A carried device that is also this computer's capture source would feed
// another group's audio into our own broadcast.
func TestReceivedAudioSkipsCaptureEndpoint(t *testing.T) {
	m := &testMix{}
	in := &netInput{}
	in.push(encodePCM16(sine(10), 48000), "lan")
	s := playbackSession{backend: m, source: "sony", remote: in, sinks: map[string]*playbackSink{}}
	defer s.close()
	st := s.reconcile(targets(testPlayer(deskSony), testPlayer(deskBuds)))
	if m.outputs["sony"] != nil || st.Outputs[deskSony] == "Routed" || st.Outputs[deskBuds] != "Routed" {
		t.Fatal("received audio reached the capture endpoint", st)
	}
}

func TestPlaybackBoundedBacklog(t *testing.T) {
	q := sampleQueue{limit: 6}
	q.push([]float32{1, 2, 3, 4})
	q.push([]float32{5, 6, 7, 8})
	if !slices.Equal(q.data, []float32{3, 4, 5, 6, 7, 8}) {
		t.Fatal(q.data)
	}
	q.push([]float32{9, 10, 11, 12, 13, 14, 15, 16})
	if !slices.Equal(q.data, []float32{11, 12, 13, 14, 15, 16}) {
		t.Fatal(q.data)
	}
}

// Choosing a source never captures. Only an active group on this computer does.
func TestPlaybackCaptureOnlyForActiveGroup(t *testing.T) {
	desktopFakes(t)
	g := desktopHeadsets(config{})
	defer g.shutdown()
	if err := g.command(cmdArgs{Action: "playback", Source: "unlisted"}); err == nil {
		t.Fatal("accepted arbitrary source")
	}
	if err := g.command(cmdArgs{Action: "playback", Source: "virtual"}); err != nil {
		t.Fatal(err)
	}
	g.reconcileGroups()
	if p := g.playback.snapshot(); loadConfig().Playback != "virtual" || p.Capture != "virtual" || p.Source != "" {
		t.Fatal("source not saved, or captured without a group")
	}
	self := g.groupView().Self
	save := broadcastGroup{Name: "Desk", Source: self, Devices: []string{deskSony}}
	if err := g.command(cmdArgs{Action: "broadcast", Op: "save", Group: &save}); err == nil {
		t.Fatal("added a device no member reported")
	}
	listPaired = func() ([]pairedDevice, error) {
		return []pairedDevice{{Address: deskSony, Name: "Speaker", Connected: new(true)}}, nil
	}
	t.Cleanup(func() { listPaired = func() ([]pairedDevice, error) { return nil, nil } })
	g.groups.refreshed = time.Time{}
	g.reconcileGroups()
	if err := g.command(cmdArgs{Action: "broadcast", Op: "save", Group: &save}); err != nil {
		t.Fatal(err)
	}
	id := loadConfig().Broadcast.Groups[0].ID
	g.reconcileGroups()
	if g.playback.snapshot().Source != "" {
		t.Fatal("inactive group captured")
	}
	if err := g.command(cmdArgs{Action: "broadcast", Op: "activate", Code: id, On: true, Version: 1}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		g.reconcileGroups()
		p := g.playback.snapshot()
		return p.Source == "virtual" && p.Outputs[deskSony] == "Routed"
	})
	if err := g.command(cmdArgs{Action: "broadcast", Op: "activate", Code: id, On: false, Version: 1}); err == nil {
		t.Fatal("accepted an edit based on an old version")
	}
	if err := g.command(cmdArgs{Action: "broadcast", Op: "activate", Code: id, On: false, Version: 2}); err != nil {
		t.Fatal(err)
	}
	g.reconcileGroups()
	if g.playback.snapshot().Source != "" {
		t.Fatal("capture kept running after deactivation")
	}
}

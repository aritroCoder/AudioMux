//go:build !android

package main

import (
	"errors"
	"math"
	"reflect"
	"testing"
)

func targets(hs ...*Headset) []routeTarget {
	var out []routeTarget
	for _, h := range hs {
		out = append(out, routeTarget{address: h.address, owner: h})
	}
	return out
}

func TestMixerGroupMembersAndLiveChanges(t *testing.T) {
	a, b := testPlayer(deskSony), testPlayer(deskBuds)
	m := &testMix{}
	s := playbackSession{backend: m, source: "virtual", sinks: map[string]*playbackSink{}}
	defer s.close()
	check := func(group []routeTarget, want ...string) {
		t.Helper()
		st := s.reconcile(group)
		if len(s.sinks) != len(want) {
			t.Fatalf("expected %v, got %v", want, st)
		}
		for _, addr := range want {
			if s.sinks[addr] == nil || st.Outputs[addr] != "Routed" {
				t.Fatalf("inactive %s: %v", addr, st)
			}
		}
	}
	check(nil)
	if m.input != nil {
		t.Fatal("captured without a group")
	}
	s.mix = mixSettings{Devices: map[string]mixLevel{deskSony: {Volume: 67}}}
	check(targets(a), deskSony)
	link := s.sinks[deskSony]
	s.mix.Devices[deskSony] = mixLevel{Volume: 0}
	check(targets(a), deskSony)
	if link != s.sinks[deskSony] || link.queue.level.Volume != 0 {
		t.Fatal("mute restarted stream or was ignored")
	}
	s.mix.Devices[deskSony] = mixLevel{Volume: 70, Delay: 155}
	check(targets(a), deskSony)
	if s.sinks[deskSony].queue.lead != 8640 {
		t.Fatal("incorrect delay")
	}
	s.pump()
	check(targets(a, b), deskSony, deskBuds)
	b.lock = phone
	check(targets(a, b), deskSony)
	// Speakers have no control link. Group membership alone routes them.
	check([]routeTarget{{address: deskBuds}}, deskBuds)
	check(nil)
}

func TestMixerPersistValidateAndMigrate(t *testing.T) {
	desktopFakes(t)
	g := desktopHeadsets(config{Address: deskSony, Addresses: []string{}})
	defer g.shutdown()
	set := func(a cmdArgs) {
		t.Helper()
		a.Action = "mix"
		if err := g.command(a); err != nil {
			t.Fatal(err)
		}
	}
	set(cmdArgs{Op: "volume", Address: deskSony, Level: 0})
	set(cmdArgs{Op: "delay", Address: deskSony, Level: 500})
	s := g.playback.snapshot()
	for _, a := range []cmdArgs{
		{Op: "volume", Address: deskSony, Level: 101}, {Op: "delay", Address: deskSony, Level: -1}, {Op: "delay", Address: deskSony, Level: 501},
		{Op: "mode", Mode: "solo", MAC: deskBuds}, {Op: "include", Address: deskBuds, On: true}, {Op: "volume"},
	} {
		a.Action = "mix"
		if g.command(a) == nil {
			t.Fatal("invalid setting accepted", a)
		}
	}
	c := loadConfig()
	if !reflect.DeepEqual(s.Mix, c.Mix) || c.Mix.level(deskSony) != (mixLevel{Volume: 0, Delay: 500}) {
		t.Fatal("settings changed", c.Mix)
	}
	set(cmdArgs{Op: "volume", Address: deskSony, Level: 100})
	if s.Mix.level(deskSony).Volume != 0 {
		t.Fatal("published snapshot mutated")
	}

	// An active private share becomes an active group with the same headsets.
	old := config{Member: "old", Playback: "virtual", Addresses: []string{deskSony, deskBuds},
		Mix: mixSettings{Mode: "private", Devices: map[string]mixLevel{deskBuds: {Volume: 40, Include: true}, deskSony: {Volume: 90}}}}
	g2 := desktopHeadsets(old)
	defer g2.shutdown()
	saved := loadConfig()
	p := saved.Broadcast
	if p == nil || len(p.Groups) != 1 || !p.Groups[0].Active || p.Groups[0].Source != "old" || !reflect.DeepEqual(p.Groups[0].Devices, []string{deskBuds}) {
		t.Fatalf("share not migrated: %+v", p)
	}
	if saved.Mix.Mode != "" || saved.Mix.Devices[deskBuds] != (mixLevel{Volume: 40}) {
		t.Fatalf("legacy mode kept or levels lost: %+v", saved.Mix)
	}
	old.Playback = ""
	if p := legacyPlan(old, "old"); len(p.Groups) != 0 {
		t.Fatal("stopped share became a group")
	}
}

func TestMixerDrift(t *testing.T) {
	for _, ppm := range []int{-1000, 0, 1000} {
		q := newSampleQueue(48000, mixLevel{Volume: 50, Delay: 100})
		src := make([]float32, 480)
		for i := range src {
			src[i] = float32(1 - 2*(i%2))
		}
		dst := make([]float32, 500)
		fraction := 0
		for tick := range 24000 { // 120 seconds of interleaved 5 ms packets
			q.push(src)
			fraction += 240 * ppm
			available := 240 + fraction/1000000
			fraction %= 1000000
			n := q.frames(available, 0)
			if n != available {
				t.Fatalf("starved frame %d, drift %d: %d/%d", tick, ppm, n, available)
			}
			q.pull(dst[:2*n])
			if tick < 25 && dst[0] != 0 {
				t.Fatal("played before delay")
			}
			if tick > 26 && (dst[0] != .5 || dst[1] != -.5) {
				t.Fatal("invalid gain or stereo separation")
			}
			if tick > 5000 && math.Abs(float64(len(q.data)/2-6000)) > 800 {
				t.Fatalf("clock mismatch %+d ppm, queue %d", ppm, len(q.data)/2)
			}
		}
	}
}

func TestMixerSupportedRates(t *testing.T) {
	for _, hz := range []int{8000, 16000, 44100, 48000, 96000, 192000, 384000} {
		q := newSampleQueue(hz, mixLevel{Volume: 100})
		data := make([]float32, 2048)
		for i := 1; i < 5000; i++ {
			q.push(data[:2*(i*31%991)])
			n := q.frames(i*47%1024, i%64)
			q.pull(data[:2*n])
			if len(q.data) > q.limit || len(q.data)%2 != 0 || q.phase < 0 || q.phase >= 1 {
				t.Fatalf("bad queue at %d Hz", hz)
			}
		}
	}
}

type refuseSony struct{ testMix }

func (m *refuseSony) render(id string, hz int) (renderStream, error) {
	if id == "sony" {
		return nil, errors.New("device busy")
	}
	return m.testMix.render(id, hz)
}

func TestMixerOneBusyOutputKeepsOthers(t *testing.T) {
	s := playbackSession{backend: &refuseSony{}, source: "virtual", sinks: map[string]*playbackSink{}}
	defer s.close()
	st := s.reconcile(targets(testPlayer(deskBuds), testPlayer(deskSony)))
	if st.Outputs[deskBuds] != "Routed" || st.Outputs[deskSony] != "device busy" {
		t.Fatal(st)
	}
}

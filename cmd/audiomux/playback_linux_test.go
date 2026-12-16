//go:build !android

package main

import (
	"bytes"
	"context"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Run only against a disposable private sound server with two mock BlueZ
// sinks. Never emit test signals into the user's default audio session.
func TestPlaybackIsolatedServer(t *testing.T) {
	if os.Getenv("AUDIOMUX_TEST_PULSE") == "" || os.Getenv("PULSE_SERVER") != "unix:"+os.Getenv("AUDIOMUX_TEST_PULSE") {
		t.Skip("requires private audio server")
	}
	backend := linuxPlayback{}
	stop, err := backend.init(true)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	streams := []*pulseStream{}
	for _, address := range []string{deskSony, deskBuds} {
		id, err := backend.output(address)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(id, "bluez_output.") {
			t.Fatal(id)
		}
		monitor, err := openPulse(id+".monitor", true)
		if err != nil {
			t.Fatal(err)
		}
		defer monitor.close()
		streams = append(streams, monitor)
	}
	s := playbackSession{backend: backend, source: virtualSink, sinks: map[string]*playbackSink{}, mix: mixSettings{Devices: map[string]mixLevel{deskBuds: {Volume: 50, Delay: 90}}}}
	defer s.close()
	st := s.reconcile(targets(testPlayer(deskSony), testPlayer(deskBuds)))
	if len(s.sinks) != 2 {
		t.Fatal(st)
	}
	sender, err := openPulse(virtualSink, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.close()
	q := newSampleQueue(48000, mixLevel{Volume: 100})
	signal := make([]float32, 480)
	for i := 0; i < len(signal); i += 2 {
		signal[i] = float32(.4 * math.Sin(math.Pi*float64(i)/48))
		signal[i+1] = -signal[i]
	}
	var peaks [2]float32
	var onset [2]time.Duration
	start := time.Now()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for time.Since(start) < 3*time.Second {
		<-tick.C
		q.push(signal)
		if err := sender.write(&q); err != nil {
			t.Fatal(err)
		}
		if changed, err := s.pump(); changed || err != nil {
			t.Fatal(changed, err)
		}
		for i, r := range streams {
			if err := r.read(func(buf []float32) {
				for j := 0; j < len(buf); j += 2 {
					if buf[j] > .06 && onset[i] == 0 {
						onset[i] = time.Since(start)
					}
					peaks[i] = max(peaks[i], buf[j])
					if math.Abs(float64(buf[j]+buf[j+1])) > .005 {
						t.Fatal("channels crossed")
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Log("signal peaks", peaks, "first signals", onset)
	if math.Abs(float64(peaks[0]-.4)) > .01 || math.Abs(float64(peaks[1]-.2)) > .01 {
		t.Fatal("incorrect gain")
	}
	if d := onset[1] - onset[0]; d < 40*time.Millisecond || d > 160*time.Millisecond {
		t.Fatal("unexpected inter-output delay", d)
	}
}

func TestPlaybackIsolatedMoveApp(t *testing.T) {
	if os.Getenv("AUDIOMUX_TEST_PULSE") == "" || os.Getenv("PULSE_SERVER") != "unix:"+os.Getenv("AUDIOMUX_TEST_PULSE") {
		t.Skip("requires private audio server")
	}
	b := linuxPlayback{}
	stop, err := b.init(true)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	id, err := b.output(deskSony)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pacat", "--raw", "--device="+id, "--client-name=mixer-test-client")
	cmd.Stdin = bytes.NewReader(make([]byte, 44100*4*12))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	var app appRoute
	find := func(output string) bool {
		routes, err := b.apps()
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range routes.Apps {
			if a.Name == "mixer-test-client" && a.Output == output {
				app = a
				return true
			}
		}
		return false
	}
	waitUntil(t, func() bool { return find(id) })
	if b.move(app.ID+"changed", virtualSink) == nil {
		t.Fatal("accepted stale stream")
	}
	if err = b.move(app.ID, virtualSink); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return find(virtualSink) })
	if err = b.move(app.ID, id); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return find(id) })
}

package main

import (
	"errors"
	"maps"
	"math"
	"strings"
)

// Mixer snapshots are immutable after publication. Private and solo routes
// never pick an unapproved headset, including after automatic reconnection.
type mixSettings struct {
	Mode     string              `json:"mode"`
	Target   string              `json:"target,omitempty"`
	Fallback bool                `json:"fallback,omitempty"`
	Devices  map[string]mixLevel `json:"devices,omitempty"`
}
type mixLevel struct {
	Volume  int  `json:"volume"`
	Delay   int  `json:"delay"`
	Include bool `json:"include"`
}

func (m mixSettings) level(addr string) mixLevel {
	if v, ok := m.Devices[addr]; ok {
		return v
	}
	return mixLevel{Volume: 100}
}

func (m mixSettings) validate() error {
	switch m.Mode {
	case "broadcast", "private":
		if m.Target != "" || m.Fallback {
			return errors.New("only solo mode accepts a preferred headset")
		}
	case "solo":
		if checkMAC(m.Target) != nil || m.Target != strings.ToUpper(m.Target) {
			return errors.New("choose a solo headset")
		}
	default:
		return errors.New("unknown playback mode")
	}
	for addr, v := range m.Devices {
		if checkMAC(addr) != nil || addr != strings.ToUpper(addr) || v.Volume < 0 || v.Volume > 100 || v.Delay < 0 || v.Delay > 500 {
			return errors.New("invalid device, volume or delay")
		}
	}
	return nil
}

// Each command updates only its own setting, so a second dashboard cannot
// accidentally overwrite another headset's volume or change the routing mode.
func (g *headsetGroup) setMix(a cmdArgs) error {
	r := &g.playback
	if r.backend == nil {
		return errors.New("mixing is unavailable here")
	}
	c := g.cfg
	m := &c.Mix
	switch a.Op {
	case "mode":
		m.Mode, m.Target, m.Fallback = a.Mode, strings.ToUpper(a.MAC), a.On
		if m.Target != "" {
			if _, err := g.lookup(m.Target); err != nil {
				return err
			}
		}
	case "volume", "delay", "include":
		if _, err := g.lookup(a.Address); err != nil {
			return err
		}
		v := m.level(a.Address)
		switch a.Op {
		case "volume":
			v.Volume = a.Level
		case "delay":
			v.Delay = a.Level
		case "include":
			v.Include = a.On
		}
		m.Devices = maps.Clone(m.Devices)
		if m.Devices == nil {
			m.Devices = make(map[string]mixLevel)
		}
		m.Devices[a.Address] = v
	default:
		return errors.New("unknown mixer control")
	}
	if err := m.validate(); err != nil {
		return err
	}
	if err := writeConfig(c); err != nil {
		return err
	}
	g.cfg = c
	r.mu.Lock()
	r.mix = *m
	r.mu.Unlock()
	poke(r.changed)
	return nil
}

// Every stream receives interleaved stereo at the source clock. Track how
// much sound is waiting in both queues. Slowly vary consumption by at most
// 0.25% so Bluetooth clock differences do not become growing latency.
// The user-set delay is additional to the short scheduling buffer.
type sampleQueue struct {
	data             []float32
	limit            int
	hz               int
	level            mixLevel
	phase, step, avg float64
	lead             int
	gain             float32
}

func newSampleQueue(hz int, v mixLevel) sampleQueue {
	lead := hz * (25 + v.Delay) / 1000
	return sampleQueue{hz: hz, level: v, limit: 2 * (lead + hz/8), step: 1, lead: lead, gain: float32(v.Volume) / 100}
}

func (q *sampleQueue) push(samples []float32) {
	if len(samples) >= q.limit {
		q.data = append(q.data[:0], samples[len(samples)-q.limit:]...)
		q.phase = 0
		return
	}
	if extra := len(q.data) + len(samples) - q.limit; extra > 0 {
		q.data = q.data[:copy(q.data, q.data[extra:])]
		q.phase = 0
	}
	q.data = append(q.data, samples...)
}

// frames returns the exact number of stereo frames pull can fill, including
// initial silence. A quiet input never starts an output device on its own.
func (q *sampleQueue) frames(available, pending int) int {
	if len(q.data) == 0 || available <= 0 {
		return 0
	}
	if q.lead > 0 {
		return min(available, q.lead+len(q.data)/2)
	}
	target := q.hz * (25 + q.level.Delay) / 1000
	delta := float64(len(q.data)/2+pending-target) / float64(q.hz)
	q.avg += 0.015 * (delta - q.avg)
	q.step = 1 + min(0.0025, max(-0.0025, q.avg*0.15))
	n := int(math.Floor((float64(len(q.data)/2) - q.phase) / q.step))
	return min(available, max(n, 0))
}

func (q *sampleQueue) pull(dst []float32) {
	if q.lead > 0 {
		silence := min(q.lead, len(dst)/2)
		clear(dst[:silence*2])
		q.lead -= silence
		dst = dst[silence*2:]
	}
	target := float32(q.level.Volume) / 100
	for i := 0; i < len(dst); i += 2 {
		j := int(q.phase) * 2
		next := min(j+2, len(q.data)-2)
		t := float32(q.phase - float64(j/2))
		q.gain += min(float32(0.005), max(float32(-0.005), target-q.gain))
		for c := 0; c < 2; c++ {
			a, b := q.data[j+c], q.data[next+c]
			dst[i+c] = (a + (b-a)*t) * q.gain
		}
		q.phase += q.step
	}
	used := min(int(q.phase), len(q.data)/2)
	q.phase -= float64(used)
	q.data = q.data[:copy(q.data, q.data[used*2:])]
}

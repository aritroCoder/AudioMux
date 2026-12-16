package main

import (
	"slices"
	"syscall"
	"testing"
	"unsafe"
)

// Exercise the real COM call slots, packet sizes, padding and buffer ownership
// on Windows without opening the microphone or playing on the user's hardware.
func TestPlaybackWindowsPackets(t *testing.T) {
	var capture, client, render [18]uintptr
	samples := []float32{.5, -.5, .25, -.25}
	var released, started, written int
	capture[3] = syscall.NewCallback(func(_ uintptr, data **float32, frames, flags *uint32, _, _ uintptr) uintptr {
		if released == 2 {
			return 0x8890001
		}
		*frames = 2
		if released == 0 {
			*data = &samples[0]
		} else {
			*flags = 2
		}
		return 0
	})
	capture[4] = syscall.NewCallback(func(_ uintptr, frames uintptr) uintptr {
		if frames != 2 {
			return 0x80004005
		}
		released++
		return 0
	})
	src := windowsStream{service: &audioCOM{&capture}, capacity: 480}
	q := newSampleQueue(48000, mixLevel{Volume: 50})
	q.lead = 0
	if err := src.read(q.push); err != nil {
		t.Fatal(err)
	}
	if released != 2 || !slices.Equal(q.data, []float32{.5, -.5, .25, -.25, 0, 0, 0, 0}) {
		t.Fatal(q.data, released)
	}
	samples[0] = 0
	var out [8]float32
	client[6] = syscall.NewCallback(func(_ uintptr, p *uint32) uintptr { *p = 478; return 0 })
	client[10] = syscall.NewCallback(func(_ uintptr) uintptr { started++; return 0 })
	render[3] = syscall.NewCallback(func(_ uintptr, n uintptr, ptr *unsafe.Pointer) uintptr {
		if n > 2 {
			return 0x80004005
		}
		*ptr = unsafe.Pointer(&out[written*2])
		return 0
	})
	render[4] = syscall.NewCallback(func(_ uintptr, n, flags uintptr) uintptr { written += int(n); return flags })
	dst := windowsStream{client: &audioCOM{&client}, service: &audioCOM{&render}, capacity: 480}
	for range 3 {
		if err := dst.write(&q); err != nil {
			t.Fatal(err)
		}
	}
	if started != 1 || written != 4 || out[0] != .25 || out[1] != -.25 || out[7] != 0 {
		t.Fatal(started, written, out)
	}
}

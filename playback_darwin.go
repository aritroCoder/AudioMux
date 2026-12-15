package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// Core Audio AudioQueues bind by device UID. Restrict capture to known
// playback loopbacks, never the default input or a physical microphone.
type macPlayback struct{}

func init() { systemPlayback = macPlayback{} }

type audioProperty struct{ selector, scope, element uint32 }
type audioFormat struct {
	rate                                                                           float64
	format, flags, packetBytes, packetFrames, frameBytes, channels, bits, reserved uint32
}
type queueBuffer struct {
	capacity uint32
	data     *float32
	size     uint32
}
type newQueueFunc func(*audioFormat, uintptr, uintptr, uintptr, uintptr, uint32, *uintptr) int32

var core struct {
	size                func(uint32, *audioProperty, uint32, uintptr, *uint32) int32
	get                 func(uint32, *audioProperty, uint32, uintptr, *uint32, unsafe.Pointer) int32
	newInput, newOutput newQueueFunc
	set                 func(uintptr, uint32, *objc.ID, uint32) int32
	alloc               func(uintptr, uint32, **queueBuffer) int32
	enqueue             func(uintptr, *queueBuffer, uint32, uintptr) int32
	start               func(uintptr, uintptr) int32
	dispose             func(uintptr, uint8) int32
	inputCB, outputCB   uintptr
}
var audioQueues sync.Map

func fourCC(s string) uint32 { return binary.BigEndian.Uint32([]byte(s)) }
func returnBuffer(_ uintptr, queue uintptr, b *queueBuffer) {
	if item, ok := audioQueues.Load(queue); ok {
		stream := item.(*macStream)
		select {
		case stream.buffers <- b:
		default:
		}
	}
}

var loadCoreAudio = sync.OnceValue(func() error {
	for _, name := range []string{"CoreAudio", "AudioToolbox"} {
		if _, err := purego.Dlopen("/System/Library/Frameworks/"+name+".framework/"+name, purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			return err
		}
	}
	for name, fn := range map[string]any{
		"AudioObjectGetPropertyDataSize": &core.size, "AudioObjectGetPropertyData": &core.get,
		"AudioQueueNewOutput": &core.newOutput, "AudioQueueNewInput": &core.newInput, "AudioQueueSetProperty": &core.set,
		"AudioQueueAllocateBuffer": &core.alloc, "AudioQueueEnqueueBuffer": &core.enqueue, "AudioQueueStart": &core.start, "AudioQueueDispose": &core.dispose,
	} {
		symbol, err := purego.Dlsym(purego.RTLD_DEFAULT, name)
		if err != nil {
			return err
		}
		purego.RegisterFunc(fn, symbol)
	}
	core.outputCB = purego.NewCallback(returnBuffer)
	core.inputCB = purego.NewCallback(func(ctx, queue uintptr, b *queueBuffer, _ uintptr, _ uint32, _ uintptr) { returnBuffer(ctx, queue, b) })
	return nil
})

func macAudioDevices(address string) ([]playbackDevice, error) {
	if err := loadCoreAudio(); err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(sel("new"))
	defer pool.Send(sel("drain"))
	prop := audioProperty{fourCC("dev#"), fourCC("glob"), 0}
	var size uint32
	if core.size(1, &prop, 0, 0, &size) != 0 || size < 4 || size > 65536 {
		return nil, errors.New("Core Audio device list unavailable")
	}
	ids := make([]uint32, size/4)
	if core.get(1, &prop, 0, 0, &size, unsafe.Pointer(&ids[0])) != 0 {
		return nil, errors.New("Core Audio devices changed, rescan")
	}
	list := []playbackDevice{}
	for _, id := range ids {
		var transport uint32
		n := uint32(4)
		attr := audioProperty{fourCC("tran"), fourCC("glob"), 0}
		if core.get(id, &attr, 0, 0, &n, unsafe.Pointer(&transport)) != 0 {
			continue
		}
		attr.selector = fourCC("uid ")
		var ref objc.ID
		n = 8
		if core.get(id, &attr, 0, 0, &n, unsafe.Pointer(&ref)) != 0 || ref == 0 {
			continue
		}
		uid := goString(ref)
		ref.Send(sel("release"))
		attr = audioProperty{fourCC("stm#"), fourCC("outp"), 0}
		if core.size(id, &attr, 0, 0, &n) != 0 || n == 0 {
			continue
		}
		if address == "" {
			if transport != fourCC("virt") || (uid != "BlackHole2ch_UID" && uid != "BlackHole_UID") {
				continue
			}
			attr.scope = fourCC("inpt")
			if core.size(id, &attr, 0, 0, &n) == 0 && n > 0 {
				list = append(list, playbackDevice{uid, "BlackHole · stereo loopback"})
			}
		} else if transport == fourCC("blue") || transport == fourCC("blea") {
			mac := strings.TrimSuffix(strings.ToUpper(uid), ":OUTPUT")
			if strings.ReplaceAll(mac, "-", ":") == address {
				list = append(list, playbackDevice{uid, address})
			}
		}
	}
	return list, nil
}

func (macPlayback) devices() ([]playbackDevice, error) { return macAudioDevices("") }
func (macPlayback) output(address string) (string, error) {
	out, err := macAudioDevices(address)
	if err != nil {
		return "", err
	}
	if len(out) != 1 {
		return "", errors.New("Waiting for a matching Mac Bluetooth output")
	}
	return out[0].ID, nil
}
func (macPlayback) init(bool) (func(), error) { return func() {}, loadCoreAudio() }
func (macPlayback) capture(id string) (captureStream, error) {
	list, err := macAudioDevices("")
	if err != nil {
		return nil, err
	}
	for _, d := range list {
		if d.ID == id {
			return newMacStream(id, true)
		}
	}
	return nil, errors.New("select an installed BlackHole stereo loopback")
}
func (macPlayback) render(id string, rate int) (renderStream, error) {
	if rate != 48000 {
		return nil, errors.New("expected 48 kHz input")
	}
	return newMacStream(id, false)
}

const macFrames = 480

type macStream struct {
	queue   uintptr
	buffers chan *queueBuffer
	started bool
	last    time.Time
}

func newMacStream(uid string, input bool) (*macStream, error) {
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(sel("new"))
	defer pool.Send(sel("drain"))
	stream := &macStream{buffers: make(chan *queueBuffer, 6), last: time.Now()}
	format := audioFormat{48000, fourCC("lpcm"), 9, 8, 1, 8, 2, 32, 0} // packed float32
	create, cb := core.newOutput, core.outputCB
	if input {
		create, cb = core.newInput, core.inputCB
	}
	if status := create(&format, cb, 0, 0, 0, 0, &stream.queue); status != 0 {
		return nil, fmt.Errorf("Core Audio queue unavailable (%d)", status)
	}
	audioQueues.Store(stream.queue, stream)
	fail := func() (*macStream, error) {
		stream.close()
		return nil, errors.New("could not open the chosen Core Audio device. Check audio access and device availability")
	}
	identity := nsString(uid)
	if core.set(stream.queue, fourCC("aqcd"), &identity, 8) != 0 {
		return fail()
	}
	for range cap(stream.buffers) {
		var buf *queueBuffer
		if core.alloc(stream.queue, macFrames*8, &buf) != 0 {
			return fail()
		}
		if input {
			if core.enqueue(stream.queue, buf, 0, 0) != 0 {
				return fail()
			}
		} else {
			stream.buffers <- buf
		}
	}
	if input {
		if core.start(stream.queue, 0) != 0 {
			return fail()
		}
		stream.started = true
	}
	return stream, nil
}
func (m *macStream) close() {
	audioQueues.Delete(m.queue)
	core.dispose(m.queue, 1)
}
func (m *macStream) rate() int { return 48000 }
func (m *macStream) read(push func([]float32)) error {
	for range len(m.buffers) {
		buf := <-m.buffers
		if buf.size > buf.capacity || buf.size%8 != 0 {
			return errors.New("invalid Core Audio packet")
		}
		push(unsafe.Slice(buf.data, buf.size/4))
		if core.enqueue(m.queue, buf, 0, 0) != 0 {
			return errors.New("Core Audio source disconnected")
		}
		m.last = time.Now()
	}
	if time.Since(m.last) > 3*time.Second {
		return errors.New("no audio from the virtual input. Check microphone access in System Settings")
	}
	return nil
}
func (m *macStream) write(q *sampleQueue) error {
	for range len(m.buffers) {
		n := q.frames(macFrames, (cap(m.buffers)-len(m.buffers))*macFrames)
		if n == 0 {
			break
		}
		buf := <-m.buffers
		q.pull(unsafe.Slice(buf.data, n*2))
		buf.size = uint32(n * 8)
		if core.enqueue(m.queue, buf, 0, 0) != 0 {
			return errors.New("Core Audio output disconnected")
		}
		if !m.started {
			if core.start(m.queue, 0) != 0 {
				return errors.New("Core Audio output unavailable")
			}
			m.started = true
		}
		m.last = time.Now()
	}
	if len(m.buffers) == 0 && time.Since(m.last) > time.Second {
		return errors.New("Core Audio output stalled")
	}
	return nil
}

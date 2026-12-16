package main

import (
	"encoding/binary"
	"errors"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsPlayback struct{}

func init() { systemPlayback = windowsPlayback{} }

func (windowsPlayback) devices() ([]playbackDevice, error) {
	outputs, err := windowsOutputs()
	list := []playbackDevice{}
	for _, o := range outputs {
		// Only playback endpoints. Never offer a microphone or capture a call profile.
		if o.bus != "BTHHFENUM" {
			list = append(list, o.playbackDevice)
		}
	}
	return list, err
}

func (windowsPlayback) output(address string) (string, error) {
	stereo, _, err := headsetOutputs(address)
	if err != nil {
		return "", err
	}
	if stereo == "" {
		return "", errors.New("Waiting for Windows stereo output")
	}
	return stereo, nil
}

// USB headsets, and jack endpoints Windows reports as headphones or a
// headset. Those turn inactive when unplugged. A jack shared with the
// speakers reports Speakers, so it is left out, including on motherboards
// whose built-in sound card is USB: Windows files those under the computer.
// Intel Smart Sound laptops enumerate USB headsets under INTELAUDIO, next to
// the built-in speakers, which only the computer's container tells apart.
func (windowsPlayback) wired() ([]wiredOutput, error) {
	outputs, err := windowsOutputs()
	machine := windows.GUID{Data4: [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	var list []wiredOutput
	for _, o := range outputs {
		const headphones, headset, display = 3, 5, 9
		usb := o.bus == "USB" || o.bus == "INTELAUDIO"
		jack := (o.form == headphones || o.form == headset) && !strings.HasPrefix(o.bus, "BTH")
		if usb && o.form != display && o.container != machine || jack {
			list = append(list, wiredOutput{o.Name, o.Name, o.ID})
		}
	}
	return list, err
}

func (windowsPlayback) init(bool) (func(), error) {
	if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil && err != syscall.Errno(1) {
		return nil, err
	}
	return windows.CoUninitialize, nil
}

type windowsStream struct {
	client, service *audioCOM
	hz              int
	capacity        uint32
	started         bool
}

func (w *windowsStream) rate() int { return w.hz }

func (w *windowsStream) close() {
	if w.started {
		w.client.call(11)
	} // IAudioClient::Stop
	if w.service != nil {
		w.service.call(2)
	}
	w.client.call(2)
}

func (w *windowsStream) start() error {
	if err := w.client.call(10); err != nil {
		return err
	}
	w.started = true
	return nil
}

func (w *windowsStream) initialize(format unsafe.Pointer, flags uintptr, iid string) error {
	// Shared mode, 100 ms capacity. Render only as packets arrive.
	if err := w.client.call(3, 0, flags, 1000000, 0, uintptr(format), 0); err != nil {
		return err
	}
	if err := w.client.call(4, uintptr(unsafe.Pointer(&w.capacity))); err != nil {
		return err
	}
	id, _ := windows.GUIDFromString(iid)
	return w.client.call(14, uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&w.service)))
}

// Read only the mix of the explicitly selected playback device, including
// a virtual cable's render endpoint. There is no microphone or recording file.
func (windowsPlayback) capture(id string) (captureStream, error) {
	client, err := openAudioClient(id)
	if err != nil {
		return nil, err
	}
	w := &windowsStream{client: client}
	var format unsafe.Pointer
	if err := client.call(8, uintptr(unsafe.Pointer(&format))); err != nil {
		w.close()
		return nil, err
	}
	defer windows.CoTaskMemFree(format)
	head := unsafe.Slice((*byte)(format), 18)
	le := binary.LittleEndian
	w.hz = int(le.Uint32(head[4:]))
	tag := le.Uint16(head)
	floating := tag == 3                             // WAVE_FORMAT_IEEE_FLOAT
	if tag == 0xfffe && le.Uint16(head[16:]) >= 22 { // WAVEFORMATEXTENSIBLE
		var subtype windows.GUID
		binary.Decode(unsafe.Slice((*byte)(format), 40)[24:], le, &subtype)
		ieee, _ := windows.GUIDFromString("{00000003-0000-0010-8000-00AA00389B71}")
		floating = subtype == ieee
	}
	if !floating || le.Uint16(head[2:]) != 2 || le.Uint16(head[12:]) != 8 || le.Uint16(head[14:]) != 32 || w.hz < 8000 || w.hz > 384000 {
		w.close()
		return nil, errors.New("choose a stereo playback source in Windows Sound settings")
	}
	// AUDCLNT_STREAMFLAGS_LOOPBACK, IAudioCaptureClient
	if err = w.initialize(format, 0x20000, "{C8ADBD64-E71E-48A0-A4DE-185C395CD317}"); err == nil {
		err = w.start()
	}
	if err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *windowsStream) read(push func([]float32)) error {
	// Bound work per tick even if a device continuously queues packets.
	for i := 0; i < 32; i++ {
		var frames, flags uint32
		var data *float32
		if err := w.service.call(3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0); err != nil {
			return err
		}
		if frames == 0 {
			return nil
		} // AUDCLNT_S_BUFFER_EMPTY
		if frames > w.capacity || (data == nil && flags&2 == 0) {
			w.service.call(4, uintptr(frames))
			return errors.New("invalid Windows playback packet")
		}
		if flags&2 != 0 {
			push(make([]float32, int(frames)*2)) // AUDCLNT_BUFFERFLAGS_SILENT
		} else {
			push(unsafe.Slice(data, int(frames)*2))
		}
		if err := w.service.call(4, uintptr(frames)); err != nil {
			return err
		}
	}
	return nil
}

func (windowsPlayback) render(id string, hz int) (renderStream, error) {
	client, err := openAudioClient(id)
	if err != nil {
		return nil, err
	}
	w := &windowsStream{client: client, hz: hz}
	// WAVEFORMATEX, stereo IEEE float. Windows resamples independently for
	// each Bluetooth device, including a 44.1 kHz sink on a 48 kHz source.
	var fmt [18]byte
	le := binary.LittleEndian
	le.PutUint16(fmt[:], 3)
	le.PutUint16(fmt[2:], 2)
	le.PutUint32(fmt[4:], uint32(hz))
	le.PutUint32(fmt[8:], uint32(hz*8))
	le.PutUint16(fmt[12:], 8)
	le.PutUint16(fmt[14:], 32)
	// AUTOCONVERTPCM | SRC_DEFAULT_QUALITY, IAudioRenderClient
	if err = w.initialize(unsafe.Pointer(&fmt), 0x88000000, "{F294ACFC-3146-4483-A7BF-ADDCA7C260E2}"); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *windowsStream) write(q *sampleQueue) error {
	var pending uint32
	if err := w.client.call(6, uintptr(unsafe.Pointer(&pending))); err != nil {
		return err
	}
	if pending >= w.capacity || len(q.data) == 0 {
		return nil
	}
	n := q.frames(int(w.capacity-pending), int(pending))
	if n == 0 {
		return nil
	}
	var data *float32
	if err := w.service.call(3, uintptr(n), uintptr(unsafe.Pointer(&data))); err != nil {
		return err
	}
	q.pull(unsafe.Slice(data, 2*n))
	if err := w.service.call(4, uintptr(n), 0); err != nil {
		return err
	}

	if !w.started {
		return w.start()
	}
	return nil
}

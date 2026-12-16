package main

import (
	"errors"
	"runtime"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

func init() { runCallOutput = macCallOutput }

var (
	macInputs   sync.Map // delegate -> heartbeat channel
	loadCapture = sync.OnceValues(func() (objc.Class, error) {
		if _, err := purego.Dlopen("/System/Library/Frameworks/AVFoundation.framework/AVFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
			return 0, err
		}
		return objc.RegisterClass("AudiomuxDiscardInput", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{{
			Cmd: sel("captureOutput:didOutputSampleBuffer:fromConnection:"),
			// Observe delivery only. Never read, retain, save or forward the sample.
			Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, _ uintptr, _ objc.ID) {
				if ch, ok := macInputs.Load(self); ok {
					poke(ch.(chan struct{}))
				}
			},
		}})
	})
)

// macOS selects hands-free mode when the Bluetooth microphone is in use.
// Bind to the headset's input UID explicitly. Never fall back to another mic.
func macCallOutput(address string, stop <-chan struct{}, started func()) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class, err := loadCapture()
	if err != nil {
		return err
	}
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(sel("new"))
	defer pool.Send(sel("drain"))
	devices := objc.ID(objc.GetClass("AVCaptureDevice"))
	audio := nsString("soun") // AVMediaTypeAudio
	permission := objc.Send[int64](devices, sel("authorizationStatusForMediaType:"), audio)
	if permission == 0 {
		select {
		case <-stop:
			return nil
		default:
		}
		answer := make(chan bool, 1)
		block := objc.NewBlock(func(_ objc.Block, granted bool) { answer <- granted })
		defer block.Release()
		devices.Send(sel("requestAccessForMediaType:completionHandler:"), audio, block)
		select {
		case <-stop:
			return nil
		case ok := <-answer:
			if ok {
				permission = 3
			}
		}
	}
	if permission != 3 {
		return errors.New("allow microphone access for AudioMux in macOS Privacy & Security")
	}
	list := devices.Send(sel("devicesWithMediaType:"), audio)
	var mic objc.ID
	for i := range objc.Send[uint64](list, sel("count")) {
		d := list.Send(sel("objectAtIndex:"), i)
		if matchesInputUID(goString(d.Send(sel("uniqueID"))), address) {
			mic = d
			break
		}
	}
	if mic == 0 {
		return errors.New("could not match this Sony headset to a Mac microphone")
	}
	input := objc.ID(objc.GetClass("AVCaptureDeviceInput")).Send(sel("deviceInputWithDevice:error:"), mic, uintptr(0))
	session := objc.ID(objc.GetClass("AVCaptureSession")).Send(sel("new"))
	defer session.Send(sel("release"))
	output := objc.ID(objc.GetClass("AVCaptureAudioDataOutput")).Send(sel("new"))
	defer output.Send(sel("release"))
	if input == 0 || !objc.Send[bool](session, sel("canAddInput:"), input) {
		return errors.New("could not open the Sony microphone")
	}
	session.Send(sel("addInput:"), input)
	if !objc.Send[bool](session, sel("canAddOutput:"), output) {
		return errors.New("could not start Mac hands-free mode")
	}
	session.Send(sel("addOutput:"), output)
	delegate := objc.ID(class).Send(sel("new"))
	defer delegate.Send(sel("release"))
	beats := make(chan struct{}, 1)
	macInputs.Store(delegate, beats)
	defer macInputs.Delete(delegate)
	var createQueue func(string, uintptr) uintptr
	var releaseQueue func(uintptr)
	purego.RegisterLibFunc(&createQueue, purego.RTLD_DEFAULT, "dispatch_queue_create")
	purego.RegisterLibFunc(&releaseQueue, purego.RTLD_DEFAULT, "dispatch_release")
	queue := createQueue("dev.audiomux.discard", 0)
	defer releaseQueue(queue)
	output.Send(sel("setSampleBufferDelegate:queue:"), delegate, queue)
	defer output.Send(sel("setSampleBufferDelegate:queue:"), objc.ID(0), uintptr(0))
	select {
	case <-stop:
		return nil
	default:
	}
	session.Send(sel("startRunning"))
	defer session.Send(sel("stopRunning"))
	timeout := time.NewTimer(6 * time.Second)
	defer timeout.Stop()
	active := false
	for {
		select {
		case <-stop:
			return nil
		case <-beats:
			if !active {
				started()
				active = true
			}
			timeout.Reset(3 * time.Second)
		case <-timeout.C:
			return errors.New("the Sony microphone stopped responding")
		}
	}
}

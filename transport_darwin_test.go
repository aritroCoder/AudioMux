package main

import (
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"
)

// IOBluetooth delivers these callbacks on the main thread, which also drains
// mainQueue; a callback that blocks freezes the window and every onMain call.
func TestBluetoothCallbacksNeverBlock(t *testing.T) {
	returns := func(name string, call func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { call(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked", name)
		}
	}

	delegate := objc.ID(delegateClass).Send(sel("new"))
	defer delegate.Send(sel("release"))
	l := &macLink{delegate: delegate, opened: make(chan int32, 1), signal: make(chan struct{}, 1)}
	macLinks.Store(delegate, l)
	defer macLinks.Delete(delegate)
	// A late or repeated completion after dial stopped waiting.
	for range 2 {
		returns("rfcommChannelOpenComplete", func() {
			delegate.Send(sel("rfcommChannelOpenComplete:status:"), objc.ID(0), int32(0))
		})
	}
	if len(l.opened) != 1 {
		t.Fatal("dial did not receive the first completion")
	}

	const address = "AC:80:0A:12:34:56"
	dev := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("deviceWithAddressString:"), nsString("ac-80-0a-12-34-56"))
	if dev == 0 {
		t.Fatal("IOBluetoothDevice unavailable")
	}
	done := make(chan int32, 1)
	done <- 0
	macPages.Store(address, done)
	defer macPages.Delete(address)
	returns("connectionComplete", func() {
		delegate.Send(sel("connectionComplete:status:"), dev, int32(0))
	})
	if _, ok := macPages.Load(address); ok {
		t.Fatal("callback did not claim the pending page")
	}
}

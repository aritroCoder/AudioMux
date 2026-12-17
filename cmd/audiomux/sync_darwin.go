package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"
	"golang.org/x/sys/unix"
)

var macListeners sync.Map // registration delegate -> accept callback

func incomingChannel(self objc.ID, _ objc.SEL, _ objc.ID, channel objc.ID) {
	fn, ok := macListeners.Load(self)
	if !ok {
		return
	}
	l := &macLink{channel: channel.Send(sel("retain")), delegate: objc.ID(delegateClass).Send(sel("new")), opened: make(chan int32, 1), signal: make(chan struct{}, 1)}
	macBusy.Add(1)
	macLinks.Store(l.delegate, l)
	if objc.Send[int32](channel, sel("setDelegate:"), l.delegate) != 0 {
		l.Close()
		return
	}
	fn.(func(io.ReadWriteCloser))(l)
}

func syncRecord() objc.ID {
	dict := func() objc.ID { return objc.ID(objc.GetClass("NSMutableDictionary")).Send(sel("dictionary")) }
	set := func(d objc.ID, key string, value objc.ID) { d.Send(sel("setObject:forKey:"), value, nsString(key)) }
	seq := func(values ...objc.ID) objc.ID {
		a := objc.ID(objc.GetClass("NSMutableArray")).Send(sel("array"))
		for _, v := range values {
			a.Send(sel("addObject:"), v)
		}
		return a
	}
	uuid := func(b []byte) objc.ID {
		return objc.ID(objc.GetClass("IOBluetoothSDPUUID")).Send(sel("uuidWithBytes:length:"), unsafe.Pointer(&b[0]), uint32(len(b)))
	}
	num := func(i int32) objc.ID { return objc.ID(objc.GetClass("NSNumber")).Send(sel("numberWithInt:"), i) }
	channel := dict()
	set(channel, "DataElementType", num(1))
	set(channel, "DataElementSize", num(1))
	set(channel, "DataElementValue", num(22))
	d := dict()
	set(d, "0001 - ServiceClassIDList", seq(uuid(syncUUID[:])))
	set(d, "0004 - ProtocolDescriptorList", seq(seq(uuid([]byte{1, 0})), seq(uuid([]byte{0, 3}), channel)))
	set(d, "0100 - ServiceName", nsString("AudioMux Sync"))
	return objc.ID(objc.GetClass("IOBluetoothSDPServiceRecord")).Send(sel("publishedServiceRecordWithDictionary:"), d)
}

func listenSync(ctx context.Context, accept func(io.ReadWriteCloser)) error {
	macBusy.Add(1) // before checking ctx, so a shutdown that saw zero sees this canceled
	var record, delegate, notification objc.ID
	cleanup := func() {
		macListeners.Delete(delegate)
		notification.Send(sel("unregister"))
		notification.Send(sel("release"))
		record.Send(sel("removeServiceRecord"))
		record.Send(sel("release"))
		delegate.Send(sel("release"))
		macBusy.Add(-1)
	}
	// Registration and cleanup are queued in order, even if AppKit stalls.
	defer func() { post(cleanup) }()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	daemon := bluetoothDaemon()
	if err := onMain(func() {
		record = syncRecord().Send(sel("retain"))
		var id uint8
		if record == 0 || objc.Send[int32](record, sel("getRFCOMMChannelID:"), unsafe.Pointer(&id)) != 0 || id == 0 {
			return
		}
		delegate = objc.ID(delegateClass).Send(sel("new"))
		macListeners.Store(delegate, accept)
		notification = objc.ID(objc.GetClass("IOBluetoothRFCOMMChannel")).Send(sel("registerForChannelOpenNotifications:selector:withChannelID:direction:"), delegate, sel("incoming:channel:"), id, uint32(1)).Send(sel("retain"))
	}); err != nil {
		return err
	}
	if notification == 0 {
		return errors.New("macOS could not publish the Bluetooth sync service")
	}
	return watchDaemon(ctx, daemon, 5*time.Second)
}

var (
	errBluetoothRestarted = errors.New("macOS Bluetooth restarted. Publishing the group again")
	bluetoothDaemon       = func() string { return processID("bluetoothd") }
)

// A restarted bluetoothd has forgotten the published service and the channel
// registration, so members can't find this host until the caller publishes them again.
// first is the daemon that was running before they were published.
func watchDaemon(ctx context.Context, first string, every time.Duration) error {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			// Empty while the daemon is between instances.
			if now := bluetoothDaemon(); now != "" && now != first {
				return errBluetoothRestarted
			}
		}
	}
}

// processID identifies one instance of the named process, or is "" if none is running.
func processID(name string) string {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return ""
	}
	for _, p := range procs {
		if unix.ByteSliceToString(p.Proc.P_comm[:]) == name {
			return fmt.Sprintf("%d@%d.%d", p.Proc.P_pid, p.Proc.P_starttime.Sec, p.Proc.P_starttime.Usec)
		}
	}
	return ""
}

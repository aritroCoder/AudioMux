package main

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// AppKit and IOBluetooth live on the main thread (IOBluetooth delivers its callbacks on the
// main run loop), so the main goroutine keeps it and other goroutines post work to it.
func init() { runtime.LockOSThread() }

var (
	sel           = objc.RegisterName
	mainQueue     = make(chan func(), 64)
	dispatchAsync func(queue, ctx, fn uintptr)
	dispatchMainQ uintptr
	drainMain     uintptr
	delegateClass objc.Class
	macLinks      sync.Map // delegate ID -> *macLink
	macClosing    sync.Map // delegate ID -> *macLink that macOS hasn't reported closed yet
	macPages      sync.Map // address -> chan int32 for a pending baseband connection
	pageDelegate  objc.ID  // main thread only, never released
	// RFCOMM channels and published services bluetoothd hasn't finished tearing down.
	macBusy atomic.Int32
)

const closeTimeout = 3 * time.Second

func init() {
	const fw = "/System/Library/Frameworks/"
	sys, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err == nil {
		_, err = purego.Dlopen(fw+"IOBluetooth.framework/IOBluetooth", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	}
	if err == nil {
		dispatchMainQ, err = purego.Dlsym(sys, "_dispatch_main_q") // what dispatch_get_main_queue() returns
	}
	if err != nil {
		panic(err)
	}
	purego.RegisterLibFunc(&dispatchAsync, sys, "dispatch_async_f")
	drainMain = purego.NewCallback(func(uintptr) {
		for {
			select {
			case fn := <-mainQueue:
				fn()
			default:
				return
			}
		}
	})

	delegateClass, err = objc.RegisterClass("AudiomuxRFCOMMDelegate", objc.GetClass("NSObject"), nil, nil, []objc.MethodDef{
		{Cmd: sel("incoming:channel:"), Fn: incomingChannel},
		{Cmd: sel("rfcommChannelOpenComplete:status:"), Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, status int32) {
			if l := linkFor(self); l != nil {
				l.down = status != 0
				select { // the main thread must never block; nobody reads after dial times out
				case l.opened <- status:
				default:
				}
			}
		}},
		{Cmd: sel("rfcommChannelData:data:length:"), Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, data unsafe.Pointer, n uint64) {
			if l := linkFor(self); l != nil {
				l.deliver(slices.Clone(unsafe.Slice((*byte)(data), n)), false)
			}
		}},
		{Cmd: sel("rfcommChannelClosed:"), Fn: func(self objc.ID, _ objc.SEL, _ objc.ID) {
			if l := linkFor(self); l != nil {
				l.down = true
				l.deliver(nil, true)
			} else if l, ok := macClosing.Load(self); ok {
				go post(l.(*macLink).release) // not from inside the channel's own callback
			}
		}},
		{Cmd: sel("connectionComplete:status:"), Fn: func(_ objc.ID, _ objc.SEL, dev objc.ID, status int32) {
			addr := strings.ToUpper(strings.ReplaceAll(goString(dev.Send(sel("addressString"))), "-", ":"))
			if done, ok := macPages.LoadAndDelete(addr); ok {
				select {
				case done.(chan int32) <- status:
				default:
				}
			}
		}},
	})
	if err != nil {
		panic(err)
	}
}

// post runs fn on the main thread once the app's run loop gets to it.
func post(fn func()) {
	mainQueue <- fn
	dispatchAsync(dispatchMainQ, 0, drainMain)
}

func onMain(fn func()) error {
	done := make(chan struct{})
	post(func() { fn(); close(done) })
	select {
	case <-done:
		return nil
	case <-time.After(15 * time.Second):
		return errors.New("macOS Bluetooth did not respond")
	}
}

func nsString(s string) objc.ID {
	return objc.ID(objc.GetClass("NSString")).Send(sel("stringWithUTF8String:"), s)
}

func goString(id objc.ID) string {
	if id == 0 {
		return ""
	}
	return objc.Send[string](id, sel("UTF8String"))
}

func pairedDevices() ([]pairedDevice, error) {
	var list []pairedDevice
	err := onMain(func() {
		arr := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("pairedDevices"))
		for i := range objc.Send[uint64](arr, sel("count")) {
			d := arr.Send(sel("objectAtIndex:"), i)
			if !isAudio(objc.Send[uint32](d, sel("classOfDevice"))) {
				continue
			}
			name, connected := goString(d.Send(sel("name"))), objc.Send[bool](d, sel("isConnected"))
			if name == "" {
				name = "Unknown"
			}
			addr := strings.ToUpper(strings.ReplaceAll(goString(d.Send(sel("addressString"))), "-", ":"))
			kind := controlKind(func(u [16]byte) bool { return serviceRecord(d, u) != 0 })
			list = append(list, pairedDevice{addr, name, &connected, kind})
		}
	})
	return list, err
}

// serviceRecord is the device's cached SDP record for the service, or 0. Main thread only.
func serviceRecord(dev objc.ID, uuid [16]byte) objc.ID {
	sdpUUID := objc.ID(objc.GetClass("IOBluetoothSDPUUID")).Send(sel("uuidWithBytes:length:"), unsafe.Pointer(&uuid[0]), uint32(len(uuid)))
	return dev.Send(sel("getServiceRecordForUUID:"), sdpUUID)
}

// localAddress is this Mac's Bluetooth address, or "" if there's no controller.
func localAddress() (addr string) {
	onMain(func() {
		if c := objc.ID(objc.GetClass("IOBluetoothHostController")).Send(sel("defaultController")); c != 0 {
			addr = goString(c.Send(sel("addressAsString")))
		}
	})
	return strings.ToUpper(strings.ReplaceAll(addr, "-", ":"))
}

// osLinkUp reports whether macOS has a Bluetooth connection to the device.
func osLinkUp(address string) (up bool) {
	onMain(func() {
		dev := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("deviceWithAddressString:"), nsString(strings.ReplaceAll(address, ":", "-")))
		up = dev != 0 && objc.Send[bool](dev, sel("isConnected"))
	})
	return up
}

type macLink struct {
	channel, delegate objc.ID // only touched on the main thread
	down              bool    // macOS reported the channel closed; main thread only
	opened            chan int32

	mu     sync.Mutex
	buf    []byte
	eof    bool
	closed bool
	signal chan struct{}
}

func linkFor(delegate objc.ID) *macLink {
	if l, ok := macLinks.Load(delegate); ok {
		return l.(*macLink)
	}
	return nil
}

func (l *macLink) deliver(data []byte, eof bool) {
	l.mu.Lock()
	if l.closed || len(l.buf)+len(data) > 2*maxSyncFrame {
		l.mu.Unlock()
		l.Close()
		return
	}
	l.buf, l.eof = append(l.buf, data...), l.eof || eof
	l.mu.Unlock()
	poke(l.signal)
}

func (l *macLink) Read(b []byte) (int, error) {
	for {
		l.mu.Lock()
		n, eof := copy(b, l.buf), l.eof
		l.buf = l.buf[n:]
		l.mu.Unlock()
		if n > 0 {
			return n, nil
		}
		if eof {
			return 0, io.EOF
		}
		<-l.signal
	}
}

func (l *macLink) Write(b []byte) (int, error) {
	var status int32
	if err := onMain(func() {
		// TLS records can span several RFCOMM frames.
		mtu := int(objc.Send[uint16](l.channel, sel("getMTU")))
		if mtu == 0 {
			status = -1
			return
		}
		for data := b; len(data) > 0; {
			n := min(len(data), mtu)
			status = objc.Send[int32](l.channel, sel("writeSync:length:"), unsafe.Pointer(&data[0]), uint16(n))
			if status != 0 {
				return
			}
			data = data[n:]
		}
	}); err != nil {
		return 0, err
	}
	if status != 0 {
		return 0, fmt.Errorf("RFCOMM write failed (0x%x)", uint32(status))
	}
	return len(b), nil
}

func (l *macLink) Close() error {
	l.mu.Lock()
	already := l.closed
	l.closed, l.eof = true, true
	l.mu.Unlock()
	poke(l.signal)
	if !already {
		go post(func() {
			macLinks.Delete(l.delegate)
			if l.down {
				l.release()
				return
			}
			// Keep the delegate until macOS confirms, so quitting can wait for the disconnect.
			macClosing.Store(l.delegate, l)
			l.channel.Send(sel("closeChannel"))
			time.AfterFunc(closeTimeout, func() { post(l.release) })
		})
	}
	return nil
}

// Main thread only.
func (l *macLink) release() {
	if l.channel == 0 {
		return
	}
	macClosing.Delete(l.delegate)
	l.channel.Send(sel("setDelegate:"), objc.ID(0))
	l.channel.Send(sel("release"))
	l.delegate.Send(sel("release"))
	l.channel = 0
	macBusy.Add(-1)
}

// bluetoothd finishes closing a channel, and unpublishing the service it came in
// on, only while this process is still connected to it. Quitting sooner leaves that
// RFCOMM channel stuck, refusing every member until bluetoothd restarts.
func settleLinks() {
	for deadline := time.Now().Add(closeTimeout); macBusy.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
}

// IOBluetooth silently drops an RFCOMM open to a device without an ACL link.
// Automatic headset dials wait for the OS link, so this pages a headset only on Connect.
func page(address, peer string) error {
	done := make(chan int32, 1)
	var err error
	if e := onMain(func() {
		dev := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("deviceWithAddressString:"), nsString(strings.ReplaceAll(address, ":", "-")))
		if dev == 0 {
			err = errors.New(peer + " is not paired with this Mac")
			return
		}
		if objc.Send[bool](dev, sel("isConnected")) {
			done <- 0
			return
		}
		if pageDelegate == 0 {
			pageDelegate = objc.ID(delegateClass).Send(sel("new"))
		}
		macPages.Store(address, done)
		if st := objc.Send[int32](dev, sel("openConnection:"), pageDelegate); st != 0 {
			macPages.Delete(address)
			err = fmt.Errorf("could not reach the %s (0x%x)", peer, uint32(st))
		}
	}); e != nil {
		return e
	}
	if err != nil {
		return err
	}
	select {
	case status := <-done:
		if status != 0 {
			return fmt.Errorf("%s did not answer (0x%x)", peer, uint32(status))
		}
		return nil
	case <-time.After(20 * time.Second):
		macPages.CompareAndDelete(address, done)
		return errors.New(peer + " did not answer")
	}
}

func dial(address string, uuid [16]byte) (io.ReadWriteCloser, error) {
	peer, service := "headset", "control connection"
	if uuid == syncUUID {
		peer, service = "group computer", "AudioMux connection"
	}
	if err := page(address, peer); err != nil {
		return nil, err
	}
	l := &macLink{opened: make(chan int32, 1), signal: make(chan struct{}, 1)}
	var err error
	if e := onMain(func() { err = l.open(address, uuid) }); e != nil {
		return nil, e
	}
	if err != nil {
		return nil, err
	}
	select {
	case status := <-l.opened:
		if status == 0 {
			return l, nil
		}
		err = fmt.Errorf("%s refused the %s (0x%x)", peer, service, uint32(status))
	case <-time.After(20 * time.Second):
		err = fmt.Errorf("%s did not accept the %s", peer, service)
	}
	l.Close()
	if uuid == syncUUID {
		// The group may have moved to another RFCOMM channel since macOS cached it.
		onMain(func() {
			if dev := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("deviceWithAddressString:"), nsString(strings.ReplaceAll(address, ":", "-"))); dev != 0 {
				refreshServices(dev, address)
			}
		})
	}
	return nil, err
}

// While a link is up, macOS answers SDP queries from the records it fetched
// when the link came up, so a group the computer started hosting since then,
// or moved to a new channel, stays invisible. A new link fetches them again.
const sdpRefreshEvery = time.Minute

var sdpRefreshed = map[string]time.Time{} // address -> last forced reconnect, main thread only

// Rate limited, because a computer that isn't hosting would otherwise lose its
// link every few seconds.
func reconnectForServices(address string, connected bool, now time.Time) bool {
	if !connected || now.Sub(sdpRefreshed[address]) < sdpRefreshEvery {
		return false
	}
	sdpRefreshed[address] = now
	return true
}

// Main thread only. The next dial pages the computer again.
func refreshServices(dev objc.ID, address string) {
	if reconnectForServices(address, objc.Send[bool](dev, sel("isConnected")), time.Now()) {
		dev.Send(sel("closeConnection"))
	} else {
		dev.Send(sel("performSDPQuery:"), objc.ID(0))
	}
}

func (l *macLink) open(address string, uuid [16]byte) error {
	dev := objc.ID(objc.GetClass("IOBluetoothDevice")).Send(sel("deviceWithAddressString:"), nsString(strings.ReplaceAll(address, ":", "-")))
	if dev == 0 {
		if uuid == syncUUID {
			return errors.New("group computer is not paired with this Mac")
		}
		return errors.New("headset is not paired with this Mac")
	}
	record := serviceRecord(dev, uuid)
	if record == 0 {
		if uuid == syncUUID {
			refreshServices(dev, address)
			return errors.New("looking for the AudioMux Bluetooth service")
		}
		dev.Send(sel("performSDPQuery:"), objc.ID(0))
		return errors.New("control service not found yet; asking the headset and retrying")
	}
	var channelID uint8
	if st := objc.Send[int32](record, sel("getRFCOMMChannelID:"), unsafe.Pointer(&channelID)); st != 0 {
		return fmt.Errorf("could not read the RFCOMM channel (0x%x)", uint32(st))
	}
	l.delegate = objc.ID(delegateClass).Send(sel("new"))
	macLinks.Store(l.delegate, l)
	var channel objc.ID
	if st := objc.Send[int32](dev, sel("openRFCOMMChannelAsync:withChannelID:delegate:"), unsafe.Pointer(&channel), channelID, l.delegate); st != 0 {
		macLinks.Delete(l.delegate)
		l.delegate.Send(sel("release"))
		return fmt.Errorf("could not open RFCOMM channel (0x%x)", uint32(st))
	}
	l.channel = channel.Send(sel("retain"))
	macBusy.Add(1)
	return nil
}

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const afBTH, btProtoRFCOMM = 32, 3

var (
	ws2         = windows.NewLazySystemDLL("ws2_32.dll")
	procConnect = ws2.NewProc("connect")
	procIoctl   = ws2.NewProc("ioctlsocket")
	procSelect  = ws2.NewProc("select")
	procSend    = ws2.NewProc("send")
	procRecv    = ws2.NewProc("recv")

	bthprops       = windows.NewLazySystemDLL("bthprops.cpl")
	procFindRadio  = bthprops.NewProc("BluetoothFindFirstRadio")
	procFindClose  = bthprops.NewProc("BluetoothFindRadioClose")
	procRadioInfo  = bthprops.NewProc("BluetoothGetRadioInfo")
	procDeviceInfo = bthprops.NewProc("BluetoothGetDeviceInfo")
)

// Windows closes Bluetooth sockets when the process exits.
func settleLinks() {}

// localAddress is this computer's Bluetooth address, or "" if there's no radio or it's off.
func localAddress() string {
	if procFindRadio.Find() != nil {
		return ""
	}
	params := uint32(4) // BLUETOOTH_FIND_RADIO_PARAMS is just its own size
	var radio windows.Handle
	find, _, _ := procFindRadio.Call(uintptr(unsafe.Pointer(&params)), uintptr(unsafe.Pointer(&radio)))
	if find == 0 {
		return ""
	}
	procFindClose.Call(find)
	defer windows.CloseHandle(radio)
	// BLUETOOTH_RADIO_INFO (520 bytes): dwSize, padding, 8-byte address, then name and IDs.
	var info [65]uint64
	info[0] = 520
	if r, _, _ := procRadioInfo.Call(uintptr(radio), uintptr(unsafe.Pointer(&info[0]))); r != 0 {
		return ""
	}
	return colonMAC(fmt.Sprintf("%012X", info[1]&0xFFFFFFFFFFFF))
}

func colonMAC(hex12 string) string {
	return strings.ToUpper(hex12[0:2] + ":" + hex12[2:4] + ":" + hex12[4:6] + ":" + hex12[6:8] + ":" + hex12[8:10] + ":" + hex12[10:12])
}

func init() {
	var d windows.WSAData
	windows.WSAStartup(0x0202, &d)
}

func dial(address string, u [16]byte) (io.ReadWriteCloser, error) {
	bth, err := strconv.ParseUint(strings.ReplaceAll(address, ":", ""), 16, 64)
	if err != nil {
		return nil, err
	}
	// SOCKADDR_BTH is packed (30 bytes): family u16, btAddr u64, serviceClassId GUID, port u32.
	// With port 0 and the service GUID set, Windows does the SDP lookup itself.
	var sa [30]byte
	binary.LittleEndian.PutUint16(sa[0:], afBTH)
	binary.LittleEndian.PutUint64(sa[2:], bth)
	binary.LittleEndian.PutUint32(sa[10:], binary.BigEndian.Uint32(u[0:4]))
	binary.LittleEndian.PutUint16(sa[14:], binary.BigEndian.Uint16(u[4:6]))
	binary.LittleEndian.PutUint16(sa[16:], binary.BigEndian.Uint16(u[6:8]))
	copy(sa[18:26], u[8:])

	s, err := windows.Socket(afBTH, windows.SOCK_STREAM, btProtoRFCOMM)
	if err != nil {
		return nil, dialErr(err)
	}
	if err := connectRFCOMM(s, &sa); err != nil {
		windows.Closesocket(s)
		return nil, connectErr(address, u, err)
	}
	return &winLink{s: s}, nil
}

// Windows can spend a minute opening an unavailable RFCOMM channel. Bound
// that wait without racing a blocking connect against closesocket. The
// established link still uses blocking send/recv.
func connectRFCOMM(s windows.Handle, sa *[30]byte) error {
	const fionbio, soError = 0x8004667e, 0x1007
	setNonblocking := func(on uint32) error {
		if r, _, err := procIoctl.Call(uintptr(s), fionbio, uintptr(unsafe.Pointer(&on))); int32(r) != 0 {
			return err
		}
		return nil
	}
	if err := setNonblocking(1); err != nil {
		return err
	}
	if r, _, err := procConnect.Call(uintptr(s), uintptr(unsafe.Pointer(sa)), uintptr(len(sa))); int32(r) != 0 {
		if !errors.Is(err, windows.WSAEWOULDBLOCK) {
			return err
		}
		// Winsock fd_set with a single SOCKET. A failed connect marks
		// exceptfds, a successful one marks writefds.
		type fdSet struct {
			count uint32
			fd    windows.Handle
		}
		write, failed := fdSet{1, s}, fdSet{1, s}
		timeout := windows.Timeval{Sec: 12}
		n, _, err := procSelect.Call(0, 0, uintptr(unsafe.Pointer(&write)), uintptr(unsafe.Pointer(&failed)), uintptr(unsafe.Pointer(&timeout)))
		switch int32(n) {
		case -1:
			return err
		case 0:
			return windows.WSAETIMEDOUT
		}
		if failed.count != 0 {
			code, err := windows.GetsockoptInt(s, windows.SOL_SOCKET, soError)
			if err != nil {
				return err
			}
			if code == 0 {
				return windows.WSAECONNREFUSED
			}
			return syscall.Errno(code)
		}
	}
	return setNonblocking(0)
}

// For Bluetooth, WSAEHOSTDOWN can mean an RFCOMM rejection even with
// audio playing. Check the OS link before suggesting a Bluetooth problem.
func connectErr(address string, u [16]byte, err error) error {
	unavailable := errors.Is(err, windows.WSAEHOSTDOWN) || errors.Is(err, windows.WSAETIMEDOUT) ||
		errors.Is(err, windows.WSAEHOSTUNREACH) || errors.Is(err, windows.WSAEADDRINUSE) ||
		errors.Is(err, windows.WSAECONNREFUSED)
	if unavailable && (u == serviceUUID || u == budsUUID) && linkUp(address) {
		return errControlUnavailable
	}
	return dialErr(err)
}

func dialErr(e error) error {
	for _, c := range []error{windows.WSAEINVAL, windows.WSAENETDOWN, windows.WSAEAFNOSUPPORT} {
		if errors.Is(e, c) {
			return errors.New("Bluetooth is turned off on this computer")
		}
	}
	if errors.Is(e, windows.WSAEHOSTDOWN) || errors.Is(e, windows.WSAEADDRINUSE) {
		return errors.New("the Bluetooth service is busy or unavailable")
	}
	if errors.Is(e, windows.WSAETIMEDOUT) || errors.Is(e, windows.WSAEHOSTUNREACH) {
		return errors.New("check that the device is on, in range and connected in Windows Bluetooth settings")
	}
	return e
}

// osLinkUp reports whether Windows has a Bluetooth connection to the device.
func osLinkUp(address string) bool {
	bth, err := strconv.ParseUint(strings.ReplaceAll(address, ":", ""), 16, 64)
	if err != nil || procDeviceInfo.Find() != nil {
		return false
	}
	// BLUETOOTH_DEVICE_INFO (560 bytes): dwSize, padding, 8-byte address, class, then fConnected.
	var info [70]uint64
	info[0], info[1] = 560, bth
	r, _, _ := procDeviceInfo.Call(0, uintptr(unsafe.Pointer(&info[0])))
	return r == 0 && info[2]>>32 != 0
}

type winLink struct {
	s      windows.Handle
	closed atomic.Bool
}

func (l *winLink) Read(b []byte) (int, error) {
	r, _, e := procRecv.Call(uintptr(l.s), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0)
	if n := int32(r); n > 0 {
		return int(n), nil
	} else if n == 0 || l.closed.Load() {
		return 0, io.EOF
	}
	return 0, e
}

func (l *winLink) Write(b []byte) (int, error) {
	for sent := 0; sent < len(b); {
		r, _, e := procSend.Call(uintptr(l.s), uintptr(unsafe.Pointer(&b[sent])), uintptr(len(b)-sent), 0)
		if int32(r) <= 0 {
			return sent, e
		}
		sent += int(int32(r))
	}
	return len(b), nil
}

// Close also unblocks a recv() pending in another goroutine.
func (l *winLink) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	windows.Shutdown(l.s, windows.SHUT_RDWR)
	return windows.Closesocket(l.s)
}

func pairedDevices() ([]pairedDevice, error) {
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\BTHPORT\Parameters\Devices`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, nil
	}
	defer root.Close()
	keys, err := root.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var list []pairedDevice
	for _, key := range keys {
		k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		name, _, err := k.GetBinaryValue("Name")
		cod, _, _ := k.GetIntegerValue("COD")
		k.Close()
		if err != nil || len(key) != 12 || !isAudio(uint32(cod)) {
			continue
		}
		name, _, _ = bytes.Cut(name, []byte{0})
		sdp := cachedServices(root, key)
		kind := controlKind(func(u [16]byte) bool { return bytes.Contains(sdp, append([]byte{0x1C}, u[:]...)) }) // UUID128 element
		up := osLinkUp(colonMAC(key))
		list = append(list, pairedDevice{colonMAC(key), string(name), &up, kind})
	}
	return list, nil
}

// cachedServices returns the SDP records Windows cached from the device, run together.
func cachedServices(root registry.Key, key string) (sdp []byte) {
	k, err := registry.OpenKey(root, key+`\CachedServices`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	names, _ := k.ReadValueNames(-1)
	for _, n := range names {
		v, _, _ := k.GetBinaryValue(n)
		sdp = append(sdp, v...)
	}
	return sdp
}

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
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const afBTH, btProtoRFCOMM = 32, 3

var (
	ws2         = windows.NewLazySystemDLL("ws2_32.dll")
	procConnect = ws2.NewProc("connect")
	procSend    = ws2.NewProc("send")
	procRecv    = ws2.NewProc("recv")

	bthprops       = windows.NewLazySystemDLL("bthprops.cpl")
	procFindRadio  = bthprops.NewProc("BluetoothFindFirstRadio")
	procFindClose  = bthprops.NewProc("BluetoothFindRadioClose")
	procRadioInfo  = bthprops.NewProc("BluetoothGetRadioInfo")
	procDeviceInfo = bthprops.NewProc("BluetoothGetDeviceInfo")
)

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
	if r, _, e := procConnect.Call(uintptr(s), uintptr(unsafe.Pointer(&sa[0])), uintptr(len(sa))); int32(r) != 0 {
		windows.Closesocket(s)
		return nil, dialErr(e)
	}
	return &winLink{s: s}, nil
}

// With the radio off (or no adapter), Winsock fails the RFCOMM socket/connect with these generic
// codes; the address we build is always valid, so WSAEINVAL here means the radio, not our input.
// A headset that never answers the page (off, out of range, or both multipoint slots taken by
// other devices) fails with a timeout or host-down code instead.
func dialErr(e error) error {
	for _, c := range []error{windows.WSAEINVAL, windows.WSAENETDOWN, windows.WSAEAFNOSUPPORT} {
		if errors.Is(e, c) {
			return errors.New("Bluetooth is turned off on this computer")
		}
	}
	for _, c := range []error{windows.WSAETIMEDOUT, windows.WSAEHOSTDOWN, windows.WSAEHOSTUNREACH} {
		if errors.Is(e, c) {
			return errors.New("it didn't answer. It may be off, out of range, or already connected to two other devices; disconnect one of them")
		}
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
		list = append(list, pairedDevice{colonMAC(key), string(name), nil, kind})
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

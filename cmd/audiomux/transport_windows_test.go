package main

import (
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsControlErrors(t *testing.T) {
	old := linkUp
	t.Cleanup(func() { linkUp = old })
	linkUp = func(addr string) bool { return addr == deskSony || addr == deskBuds }
	for _, e := range []error{windows.WSAEHOSTDOWN, windows.WSAETIMEDOUT, windows.WSAEHOSTUNREACH, windows.WSAEADDRINUSE, windows.WSAECONNREFUSED} {
		for _, tc := range []struct {
			addr string
			uuid [16]byte
			want bool
		}{
			{deskSony, serviceUUID, true},
			{deskBuds, budsUUID, true},
			{laptop, serviceUUID, false},
			{deskSony, syncUUID, false},
		} {
			err := connectErr(tc.addr, tc.uuid, e)
			if errors.Is(err, errControlUnavailable) != tc.want {
				t.Errorf("%s / %x / %v: %v", tc.addr, tc.uuid, e, err)
			}
		}
	}
	if err := connectErr(deskSony, serviceUUID, windows.WSAEACCES); !errors.Is(err, windows.WSAEACCES) {
		t.Fatalf("lost authentication error: %v", err)
	}
}

// Exercise Winsock connect, select and the switch back to blocking reads
// with a loopback socket so CI doesn't need a Bluetooth adapter.
func TestWindowsConnectBlockingRead(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s, err := windows.Socket(windows.AF_INET, windows.SOCK_STREAM, windows.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	l := &winLink{s: s}
	defer l.Close()
	var sa [30]byte
	binary.LittleEndian.PutUint16(sa[:], windows.AF_INET)
	binary.BigEndian.PutUint16(sa[2:], uint16(ln.Addr().(*net.TCPAddr).Port))
	copy(sa[4:], []byte{127, 0, 0, 1})
	if err := connectRFCOMM(s, &sa); err != nil {
		t.Fatal(err)
	}
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		time.Sleep(50 * time.Millisecond)
		c.Write([]byte{42})
		c.Close()
	}()
	var b [1]byte
	if n, err := l.Read(b[:]); err != nil || n != 1 || b[0] != 42 {
		t.Fatalf("read after connect: %d, %v, %v", n, b, err)
	}
}

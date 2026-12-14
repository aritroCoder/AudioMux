package main

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func listenSync(ctx context.Context, accept func(io.ReadWriteCloser)) error {
	s, err := windows.Socket(afBTH, windows.SOCK_STREAM, btProtoRFCOMM)
	if err != nil {
		return dialErr(err)
	}
	closeSocket := sync.OnceFunc(func() { windows.Closesocket(s) })
	defer closeSocket()
	var raw syscall.RawSockaddrAny
	sa := unsafe.Slice((*byte)(unsafe.Pointer(&raw)), 30)
	binary.LittleEndian.PutUint16(sa, afBTH)
	binary.LittleEndian.PutUint32(sa[26:], 0xffffffff) // BT_PORT_ANY
	n := int32(len(sa))
	if r, _, e := ws2.NewProc("bind").Call(uintptr(s), uintptr(unsafe.Pointer(&raw)), uintptr(n)); int32(r) != 0 {
		return e
	}
	if r, _, e := ws2.NewProc("getsockname").Call(uintptr(s), uintptr(unsafe.Pointer(&raw)), uintptr(unsafe.Pointer(&n))); int32(r) != 0 {
		return e
	}
	if err := windows.Listen(s, 6); err != nil {
		return err
	}
	u := syncUUID
	guid := windows.GUID{Data1: binary.BigEndian.Uint32(u[:4]), Data2: binary.BigEndian.Uint16(u[4:6]), Data3: binary.BigEndian.Uint16(u[6:8]), Data4: [8]byte(u[8:])}
	info := windows.CSAddrInfo{LocalAddr: windows.SocketAddress{Sockaddr: &raw, SockaddrLength: n}, SocketType: windows.SOCK_STREAM, Protocol: btProtoRFCOMM}
	name, _ := windows.UTF16PtrFromString("AudioMux Sync")
	query := windows.WSAQUERYSET{ServiceInstanceName: name, ServiceClassId: &guid, NameSpace: windows.NS_BTH, NumberOfCsAddrs: 1, SaBuffer: &info}
	query.Size = uint32(unsafe.Sizeof(query))
	service := ws2.NewProc("WSASetServiceW")
	if r, _, e := service.Call(uintptr(unsafe.Pointer(&query)), 0, 0); int32(r) != 0 {
		return e
	}
	defer service.Call(uintptr(unsafe.Pointer(&query)), 2, 0) // RNRSERVICE_DELETE
	stop := context.AfterFunc(ctx, closeSocket)
	defer stop()
	procAccept := ws2.NewProc("accept")
	for ctx.Err() == nil {
		fd, _, e := procAccept.Call(uintptr(s), 0, 0)
		if windows.Handle(fd) == windows.InvalidHandle {
			return e
		}
		accept(&winLink{s: windows.Handle(fd)})
	}
	return ctx.Err()
}

//go:build !android

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// Registering a BlueZ profile publishes SDP and delivers accepted RFCOMM
// descriptors without requiring a privileged local SDP socket.
type syncProfile struct {
	accept  func(io.ReadWriteCloser)
	cancel  context.CancelFunc
	streams sync.Map
}

func (p *syncProfile) Release() *dbus.Error { p.cancel(); return nil }

func (p *syncProfile) RequestDisconnection(path dbus.ObjectPath) *dbus.Error {
	if f, ok := p.streams.LoadAndDelete(path); ok {
		f.(*os.File).Close()
	}
	return nil
}

func (p *syncProfile) NewConnection(path dbus.ObjectPath, fd dbus.UnixFD, _ map[string]dbus.Variant) *dbus.Error {
	unix.CloseOnExec(int(fd))
	if err := unix.SetNonblock(int(fd), true); err != nil {
		unix.Close(int(fd))
		return dbus.MakeFailedError(err)
	}
	f := os.NewFile(uintptr(fd), "audiomux-sync")
	if old, ok := p.streams.Swap(path, f); ok {
		old.(*os.File).Close()
	}
	p.accept(f)
	return nil
}

func listenSync(ctx context.Context, accept func(io.ReadWriteCloser)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bus, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return err
	}
	defer bus.Close()
	const path dbus.ObjectPath = "/io/github/audiomux/Sync"
	profile := &syncProfile{accept: accept, cancel: cancel}
	if err := bus.Export(profile, path, "org.bluez.Profile1"); err != nil {
		return err
	}
	u := syncUUID
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:])
	options := map[string]dbus.Variant{
		"Name":                  dbus.MakeVariant("AudioMux Sync"),
		"Role":                  dbus.MakeVariant("server"),
		"Channel":               dbus.MakeVariant(uint16(0)), // BlueZ allocates a free RFCOMM channel
		"RequireAuthentication": dbus.MakeVariant(true),
	}
	mgr := bus.Object("org.bluez", "/org/bluez")
	if err := mgr.CallWithContext(ctx, "org.bluez.ProfileManager1.RegisterProfile", 0, path, uuid, options).Err; err != nil {
		return err
	}
	<-bus.Context().Done()
	return errors.New("Bluetooth profile closed")
}

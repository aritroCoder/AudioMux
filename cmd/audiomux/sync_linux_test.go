//go:build !android

package main

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// Exercise the actual D-Bus profile, including FD transfer and cancellation,
// on a private bus. Never register a service on the user's Bluetooth adapter.
func TestBluetoothSyncBlueZ(t *testing.T) {
	bin, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	daemon := exec.CommandContext(ctx, bin, "--session", "--nofork", "--print-address=1")
	stdout, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); daemon.Wait() }()
	addr, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", strings.TrimSpace(addr))
	bus, err := dbus.ConnectSystemBus()
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	if _, err := bus.RequestName("org.bluez", dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	registered := make(chan dbus.BusObject, 1)
	register := func(sender dbus.Sender, path dbus.ObjectPath, uuid string, opts map[string]dbus.Variant) *dbus.Error {
		if uuid != "d70aa424-8dfe-473b-b170-6eaeb2ff08c5" || opts["RequireAuthentication"].Value() != true {
			return &dbus.ErrMsgInvalidArg
		}
		registered <- bus.Object(string(sender), path)
		return nil
	}
	if err := bus.ExportMethodTable(map[string]any{"RegisterProfile": register}, "/org/bluez", "org.bluez.ProfileManager1"); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan io.ReadWriteCloser, 1)
	done := make(chan error, 1)
	go func() { done <- listenSync(ctx, func(raw io.ReadWriteCloser) { accepted <- raw }) }()
	var profile dbus.BusObject
	select {
	case profile = <-registered:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("profile did not register")
	}
	fd, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd[0])
	defer unix.Close(fd[1])
	path := dbus.ObjectPath("/org/bluez/hci0/device")
	if err := profile.CallWithContext(ctx, "org.bluez.Profile1.NewConnection", 0, path, dbus.UnixFD(fd[0]), map[string]dbus.Variant{}).Err; err != nil {
		t.Fatal(err)
	}
	raw := <-accepted
	defer raw.Close()
	if _, err := unix.Write(fd[1], []byte{42}); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	if _, err := io.ReadFull(raw, data[:]); err != nil || data[0] != 42 {
		t.Fatal("invalid stream", err)
	}
	if err := profile.CallWithContext(ctx, "org.bluez.Profile1.RequestDisconnection", 0, path).Err; err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Read(data[:]); err == nil {
		t.Fatal("stream not closed", err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("did not unregister")
	}
}

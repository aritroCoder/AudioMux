//go:build !android

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func parseMAC(address string) (a [6]byte) {
	hex.Decode(a[:], []byte(strings.ReplaceAll(address, ":", "")))
	return a
}

func dial(address string, uuid [16]byte) (io.ReadWriteCloser, error) {
	addr := parseMAC(address)
	channel, err := sdpRFCOMMChannel(addr, uuid)
	if err != nil {
		return nil, err
	}
	fd, err := btSocket(unix.SOCK_STREAM, unix.BTPROTO_RFCOMM)
	if err != nil {
		return nil, err
	}
	var le [6]byte // SockaddrRFCOMM wants the address little-endian, unlike SockaddrL2
	for i := range addr {
		le[i] = addr[5-i]
	}
	if err := unix.Connect(fd, &unix.SockaddrRFCOMM{Addr: le, Channel: channel}); err != nil {
		unix.Close(fd)
		return nil, err
	}
	// Non-blocking makes os.NewFile use the poller, so Close() unblocks a pending Read().
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "rfcomm"), nil
}

func btSocket(typ, proto int) (int, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, typ|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		return -1, err
	}
	tv := unix.Timeval{Sec: 15} // bounds connect() and the SDP round trips
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv)
	unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
	return fd, nil
}

// sdpRFCOMMChannel asks the headset's SDP server (L2CAP PSM 1) which RFCOMM channel the control
// service with this UUID is on.
func sdpRFCOMMChannel(addr [6]byte, uuid [16]byte) (byte, error) {
	fd, err := btSocket(unix.SOCK_SEQPACKET, unix.BTPROTO_L2CAP)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	if err := unix.Connect(fd, &unix.SockaddrL2{PSM: 1, Addr: addr}); err != nil {
		return 0, err
	}
	pattern := append([]byte{0x35, 0x11, 0x1C}, uuid[:]...) // sequence { UUID128 }
	attrs := []byte{0x35, 0x03, 0x09, 0x00, 0x04}           // ProtocolDescriptorList only
	var data []byte
	cont, resp := []byte{0x00}, make([]byte, 4096)
	for tid := uint16(1); ; tid++ { // ServiceSearchAttributeRequest, following continuation state
		params := slices.Concat(pattern, []byte{0xFF, 0xFF}, attrs, cont)
		req := slices.Concat([]byte{0x06}, binary.BigEndian.AppendUint16(nil, tid), binary.BigEndian.AppendUint16(nil, uint16(len(params))), params)
		if _, err := unix.Write(fd, req); err != nil {
			return 0, err
		}
		n, err := unix.Read(fd, resp)
		if err != nil {
			return 0, err
		}
		if n < 7 || resp[0] != 0x07 || 7+int(binary.BigEndian.Uint16(resp[5:7])) > n {
			return 0, errors.New("headset rejected the service lookup")
		}
		end := 7 + int(binary.BigEndian.Uint16(resp[5:7]))
		data = append(data, resp[7:end]...)
		cont = slices.Clone(resp[end:n])
		if len(cont) == 0 || cont[0] == 0 {
			break
		}
	}
	// ponytail: pattern-matches "UUID16 0x0003 (RFCOMM), uint8 channel" instead of fully parsing
	// the data-element tree; fine because we only requested this one attribute of one service.
	i := bytes.Index(data, []byte{0x19, 0x00, 0x03, 0x08})
	if i < 0 || i+4 >= len(data) {
		return 0, errors.New("control service not found (is this a WH-CH720N or Galaxy Buds?)")
	}
	return data[i+4], nil
}

var (
	deviceLine     = regexp.MustCompile(`(?m)^Device (\S+) (.*)$`)
	controllerLine = regexp.MustCompile(`(?m)^Controller (\S+)`)
	classLine      = regexp.MustCompile(`(?m)^\s*Class: 0x([0-9a-fA-F]+)`)
)

func bluetoothctl(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "bluetoothctl", args...).Output()
	return string(out)
}

// localAddress is the default adapter's Bluetooth address, or "" if there isn't one.
func localAddress() string {
	if g := controllerLine.FindStringSubmatch(bluetoothctl("show")); g != nil {
		return strings.ToUpper(g[1])
	}
	return ""
}

// The kernel closes RFCOMM sockets when the process exits.
func settleLinks() {}

// osLinkUp reports whether BlueZ has a Bluetooth connection to the device.
func osLinkUp(address string) bool {
	return strings.Contains(bluetoothctl("info", address), "Connected: yes")
}

func pairedDevices() ([]pairedDevice, error) {
	run := func(args ...string) map[string]string {
		m := map[string]string{}
		for _, g := range deviceLine.FindAllStringSubmatch(bluetoothctl(args...), -1) {
			m[g[1]] = g[2]
		}
		return m
	}
	paired := run("devices", "Paired")
	if len(paired) == 0 {
		paired = run("paired-devices") // older BlueZ
	}
	connected := run("devices", "Connected")
	var list []pairedDevice
	for a, n := range paired {
		var cod uint64
		info := bluetoothctl("info", a)
		if g := classLine.FindStringSubmatch(info); g != nil {
			cod, _ = strconv.ParseUint(g[1], 16, 32)
		}
		if !isAudio(uint32(cod)) {
			continue
		}
		_, c := connected[a]
		info = strings.ToLower(info) // lists each service as "UUID: Vendor specific (2e73a4ad-332d-…)"
		kind := controlKind(func(u [16]byte) bool {
			return strings.Contains(info, fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:]))
		})
		list = append(list, pairedDevice{a, n, &c, kind})
	}
	return list, nil
}

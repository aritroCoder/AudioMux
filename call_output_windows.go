package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func init() { runCallOutput = windowsCallOutput }

// Match the Bluetooth radio device's container, never a display name or the
// system default. Windows 11 exposes a unified render endpoint. Windows 10
// exposes a separate hands-free endpoint.
func callEndpoint(address string) (string, error) {
	stereo, handsFree, err := headsetOutputs(address)
	if err != nil {
		return "", err
	}
	if windows.RtlGetVersion().BuildNumber >= 22000 && stereo != "" {
		return stereo, nil
	}
	if handsFree != "" {
		return handsFree, nil
	}
	return "", errors.New("no active Windows hands-free output for this headset")
}

type windowsOutput struct {
	playbackDevice
	container windows.GUID
	bus       string
	form      uint64 // EndpointFormFactor
}

func headsetOutputs(address string) (string, string, error) {
	if err := checkMAC(address); err != nil {
		return "", "", err
	}
	devices, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\BTHENUM\Dev_`+strings.ReplaceAll(address, ":", ""), registry.READ)
	if err != nil {
		return "", "", errors.New("Windows cannot find this Bluetooth headset")
	}
	defer devices.Close()
	ids := make(map[windows.GUID]bool)
	nodes, err := devices.ReadSubKeyNames(-1)
	if err != nil {
		return "", "", err
	}
	for _, node := range nodes {
		k, err := registry.OpenKey(devices, node, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		id, _, _ := k.GetStringValue("ContainerID")
		k.Close()
		if g, err := windows.GUIDFromString(id); err == nil && g != (windows.GUID{}) {
			ids[g] = true
		}
	}
	outputs, err := windowsOutputs()
	if err != nil {
		return "", "", err
	}
	var stereo, handsFree string
	for _, d := range outputs {
		if !ids[d.container] {
			continue
		}
		switch d.bus {
		case "BTHENUM":
			stereo = d.ID
		case "BTHHFENUM":
			handsFree = d.ID
		}
	}
	return stereo, handsFree, nil
}

func windowsOutputs() ([]windowsOutput, error) {
	render, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\MMDevices\Audio\Render`, registry.READ)
	if err != nil {
		return nil, err
	}
	defer render.Close()
	keys, err := render.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var outputs []windowsOutput
	for _, id := range keys {
		k, err := registry.OpenKey(render, id, registry.READ)
		if err != nil {
			continue
		}
		state, _, _ := k.GetIntegerValue("DeviceState")
		p, err := registry.OpenKey(k, "Properties", registry.QUERY_VALUE)
		k.Close()
		if err != nil {
			continue
		}
		data, _, _ := p.GetBinaryValue("{8c7ed206-3f8a-4827-b3ab-ae9e1faefc6c},2") // PKEY_Device_ContainerId
		bus, _, _ := p.GetStringValue("{a45c254e-df1c-4efd-8020-67d146a850e0},24")
		form, _, _ := p.GetIntegerValue("{1da5d803-d492-4edd-8c23-e0c0ffee7f0e},0") // PKEY_AudioEndpoint_FormFactor
		name, _, _ := p.GetStringValue("{a45c254e-df1c-4efd-8020-67d146a850e0},14")
		if name == "" {
			name, _, _ = p.GetStringValue("{a45c254e-df1c-4efd-8020-67d146a850e0},2")
			adapter, _, _ := p.GetStringValue("{b3f8fa53-0004-438e-9003-51a46e139bfc},6")
			if adapter != "" {
				name += " (" + adapter + ")"
			}
		}
		p.Close()
		if state != 1 {
			continue
		}
		var container windows.GUID
		if len(data) == 24 && binary.LittleEndian.Uint32(data) == 72 {
			binary.Decode(data[8:], binary.LittleEndian, &container)
		}
		if name == "" {
			name = id
		}
		outputs = append(outputs, windowsOutput{playbackDevice{"{0.0.0.00000000}." + id, name}, container, strings.ToUpper(bus), form})
	}
	return outputs, nil
}

// Only 64-bit Windows is shipped. Each COM call and release stays on the
// thread which created the WASAPI client.
type audioCOM struct{ vtable *[18]uintptr }

//go:uintptrescapes
func (o *audioCOM) call(slot int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.vtable[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return fmt.Errorf("Windows audio error 0x%08X", uint32(r))
	}
	return nil
}

func openAudioClient(id string) (*audioCOM, error) {
	cls, _ := windows.GUIDFromString("{BCDE0395-E52F-467C-8E3D-C4579291692E}")
	enumID, _ := windows.GUIDFromString("{A95664D2-9614-4F35-A746-DE8DB63617E6}")
	clientID, _ := windows.GUIDFromString("{726778CD-F60A-4EDA-82DE-E47610CD78AA}")
	var enumerator, device, client *audioCOM
	create := windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	hr, _, _ := create.Call(uintptr(unsafe.Pointer(&cls)), 0, 1, uintptr(unsafe.Pointer(&enumID)), uintptr(unsafe.Pointer(&enumerator)))
	if int32(hr) < 0 {
		return nil, fmt.Errorf("Windows audio enumerator unavailable (0x%08X)", uint32(hr))
	}
	defer enumerator.call(2)
	name, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, err
	}
	if err := enumerator.call(5, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&device))); err != nil { // GetDevice
		return nil, err
	}
	defer device.call(2)
	if err := device.call(3, uintptr(unsafe.Pointer(&clientID)), 23, 0, uintptr(unsafe.Pointer(&client))); err != nil { // Activate IAudioClient2
		return nil, err
	}
	return client, nil
}

func windowsCallOutput(address string, stop <-chan struct{}, started func()) error {
	id, err := callEndpoint(address)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil && err != syscall.Errno(1) {
		return err
	}
	defer windows.CoUninitialize()

	client, err := openAudioClient(id)
	if err != nil {
		return err
	}
	renderID, _ := windows.GUIDFromString("{F294ACFC-3146-4483-A7BF-ADDCA7C260E2}")
	var render *audioCOM
	defer client.call(2)
	props := [4]uint32{16, 0, 3, 0}                                          // AudioClientProperties, AudioCategory_Communications
	if err := client.call(16, uintptr(unsafe.Pointer(&props))); err != nil { // SetClientProperties
		return err
	}
	var format unsafe.Pointer
	if err := client.call(8, uintptr(unsafe.Pointer(&format))); err != nil { // GetMixFormat
		return err
	}
	defer windows.CoTaskMemFree(format)
	// Shared output, 100 ms buffer. No input endpoint is opened.
	if err := client.call(3, 0, 0, 1000000, 0, uintptr(format), 0); err != nil { // Initialize
		return err
	}
	var capacity, padding uint32
	if err := client.call(4, uintptr(unsafe.Pointer(&capacity))); err != nil { // GetBufferSize
		return err
	}
	if err := client.call(14, uintptr(unsafe.Pointer(&renderID)), uintptr(unsafe.Pointer(&render))); err != nil { // GetService
		return err
	}
	defer render.call(2)
	fill := func() error {
		if err := client.call(6, uintptr(unsafe.Pointer(&padding))); err != nil { // GetCurrentPadding
			return err
		}
		if padding >= capacity {
			return nil
		}
		n := uintptr(capacity - padding)
		var data unsafe.Pointer
		if err := render.call(3, n, uintptr(unsafe.Pointer(&data))); err != nil {
			return err
		}
		return render.call(4, n, 2) // ReleaseBuffer(AUDCLNT_BUFFERFLAGS_SILENT)
	}
	select {
	case <-stop:
		return nil
	default:
	}
	if err := fill(); err != nil {
		return err
	}
	if err := client.call(10); err != nil {
		return err
	} // Start
	defer client.call(11) // Stop
	started()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-tick.C:
			if err := fill(); err != nil {
				return err
			}
		}
	}
}

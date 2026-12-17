package main

/*
#include <stdlib.h>
int am_call(int op, int id, const void *input, int input_len,
            void **output, int *output_len, char **error);
*/
import "C"

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unsafe"
)

// Android owns the BluetoothSocket. JNI moves bytes between it and the same
// protocol/session code used on desktop; no Bluetooth addresses or packets go online.
func androidCall(op, id int, input []byte) ([]byte, error) {
	var in unsafe.Pointer
	if len(input) > 0 {
		in = unsafe.Pointer(&input[0])
	}
	var out unsafe.Pointer
	var n C.int
	var detail *C.char
	status := C.am_call(C.int(op), C.int(id), in, C.int(len(input)), &out, &n, &detail)
	defer C.free(out)
	defer C.free(unsafe.Pointer(detail))
	if status != 0 {
		if detail != nil {
			return nil, errors.New(C.GoString(detail))
		}
		return nil, errors.New("Android Bluetooth bridge unavailable")
	}
	return C.GoBytes(out, n), nil
}

type androidLink struct{ id int }

func dial(address string, uuid [16]byte) (io.ReadWriteCloser, error) {
	in, _ := json.Marshal(map[string]string{
		"address": address,
		"uuid":    fmt.Sprintf("%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:]),
	})
	out, err := androidCall(2, 0, in)
	if err != nil {
		return nil, err
	}
	if len(out) != 4 {
		return nil, errors.New("invalid Android Bluetooth socket")
	}
	return &androidLink{id: int(binary.BigEndian.Uint32(out))}, nil
}

func (l *androidLink) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// The session reads 4096 bytes at a time, but pass its capacity to Java so
	// smaller reads never discard bytes from a Bluetooth frame.
	data, err := androidCall(3, l.id, binary.BigEndian.AppendUint32(nil, uint32(len(p))))
	if err != nil {
		return 0, io.EOF // Android reports the peer closing the channel as an IOException
	}
	if len(data) == 0 {
		return 0, io.EOF
	}
	return copy(p, data), nil
}

func (l *androidLink) Write(p []byte) (int, error) {
	_, err := androidCall(4, l.id, p)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (l *androidLink) Close() error {
	_, err := androidCall(5, l.id, nil)
	return err
}

func pairedDevices() ([]pairedDevice, error) {
	b, err := androidCall(1, 0, nil)
	if err != nil {
		return nil, err
	}
	var devices []pairedDevice
	err = json.Unmarshal(b, &devices)
	return devices, err
}

// Android hides the phone's adapter MAC from ordinary apps. The dashboard
// still allows selecting a playback device explicitly from the headset's list.
func localAddress() string { return "" }

func settleLinks() {}

func osLinkUp(address string) bool {
	b, err := androidCall(6, 0, []byte(address))
	return err == nil && string(b) == "true"
}

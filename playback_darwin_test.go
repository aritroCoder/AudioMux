package main

import (
	"testing"
	"unsafe"
)

// Run on the native macOS runner without requesting input access or starting
// audio. Check both dynamic symbol lookup and the ABI of the queue buffers.
func TestCoreAudioBindings(t *testing.T) {
	if err := loadCoreAudio(); err != nil {
		t.Fatal(err)
	}
	if unsafe.Sizeof(audioFormat{}) != 40 || unsafe.Sizeof(audioProperty{}) != 12 ||
		unsafe.Offsetof(queueBuffer{}.data) != 8 || unsafe.Offsetof(queueBuffer{}.size) != 16 {
		t.Fatal("Go structures do not match Core Audio")
	}
	if core.inputCB == 0 || core.outputCB == 0 {
		t.Fatal("missing Audio Queue callbacks")
	}
	var b queueBuffer
	stream := &macStream{buffers: make(chan *queueBuffer, 1)}
	const key = uintptr(1)
	audioQueues.Store(key, stream)
	defer audioQueues.Delete(key)
	returnBuffer(0, key, &b)
	if len(stream.buffers) != 1 || <-stream.buffers != &b {
		t.Fatal("queue did not receive its buffer")
	}
	audioQueues.Delete(key)
	returnBuffer(0, key, &b)
	if len(stream.buffers) != 0 {
		t.Fatal("callback reached a closed queue")
	}
}

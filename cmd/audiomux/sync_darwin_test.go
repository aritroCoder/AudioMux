package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// bluetoothd forgets this host's service when it restarts. The listener must
// return so connect publishes it again, but only for a new daemon instance.
func TestSyncListenerRepublishesAfterBluetoothRestart(t *testing.T) {
	old := bluetoothDaemon
	t.Cleanup(func() { bluetoothDaemon = old })
	var daemon atomic.Value
	daemon.Store("100@1")
	bluetoothDaemon = func() string { return daemon.Load().(string) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Restarted while the service was being published.
	if err := watchDaemon(ctx, "99@0", time.Millisecond); !errors.Is(err, errBluetoothRestarted) {
		t.Fatal("missed a restart during publishing:", err)
	}
	done := make(chan error, 1)
	go func() { done <- watchDaemon(ctx, "100@1", time.Millisecond) }()
	daemon.Store("") // stopped, not yet replaced
	time.Sleep(20 * time.Millisecond)
	daemon.Store("100@1")
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatal("stopped listening while the same daemon was running:", err)
	default:
	}
	daemon.Store("212@9")
	select {
	case err := <-done:
		if !errors.Is(err, errBluetoothRestarted) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missed the bluetoothd restart")
	}

	go func() { done <- watchDaemon(ctx, "212@9", time.Millisecond) }()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("did not stop with the group:", err)
	}
}

func TestProcessID(t *testing.T) {
	if id := processID("launchd"); !strings.HasPrefix(id, "1@") {
		t.Fatalf("launchd identified as %q", id)
	}
	if id := processID("no-such-audiomux-process"); id != "" {
		t.Fatalf("found a missing process: %q", id)
	}
}

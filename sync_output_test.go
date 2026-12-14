//go:build !android

package main

import (
	"sync/atomic"
	"testing"
	"time"
)

func groupLockSession(t *testing.T, local string) (*Headset, *atomic.Int32) {
	t.Helper()
	old := runCallOutput
	t.Cleanup(func() { runCallOutput = old })
	var streams atomic.Int32
	runCallOutput = func(address string, stop <-chan struct{}, started func()) error {
		if address != "AA:BB:CC:DD:EE:FF" {
			t.Errorf("wrong headset %s", address)
		}
		streams.Add(1)
		defer streams.Add(-1)
		started()
		<-stop
		return nil
	}
	f := &fakeHeadset{inbox: make(chan []byte, 256), autoSwitch: 1, deviceReply: deviceList(0x37, 2, 2)}
	h, _ := lockSession(t, f)
	h.mu.Lock()
	h.local, h.state.Kind, h.handsFree = local, "sony", true
	h.mu.Unlock()
	return h, &streams
}

func TestGroupOutputMirroredTarget(t *testing.T) {
	h, streams := groupLockSession(t, phone)
	code := newSyncCode(phone)
	hub := testMember(t, h, true, code)
	target := syncFollower(h.address)
	member := testMember(t, target, false, code)
	testLink(t, hub, member)
	tick := func() { hub.reconcile(); member.reconcile() }
	waitUntil(t, func() bool { tick(); return state(target).Status == "connected" })
	lock := func(mac string) {
		t.Helper()
		if err := hub.owner.command(cmdArgs{Address: h.address, Action: "lock", MAC: mac}); err != nil {
			t.Fatal(err)
		}
	}
	lock(laptop)
	waitUntil(t, func() bool { tick(); return outputState(target).Approval != "" })
	token := outputState(target).Approval
	approve := cmdArgs{Address: h.address, Action: "group_hands_free", Code: token, On: true}
	hub.mu.Lock()
	peer := hub.peers[0]
	hub.mu.Unlock()
	if peer.request(approve) == nil || outputState(target).Status != "" || streams.Load() != 0 {
		t.Fatal("remote approval allowed")
	}
	if err := member.owner.command(approve); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { tick(); return outputState(h).Remote && outputState(h).Status == "active" })
	if streams.Load() != 1 || outputState(target).Remote {
		t.Fatal("expected only local target stream")
	}
	// Don't give the follower an inventory tick between unlock and relock.
	lock("")
	lock(laptop)
	waitUntil(t, func() bool { tick(); return streams.Load() == 0 && outputState(target).Approval != token })
	if member.owner.command(approve) == nil {
		t.Fatal("reused approval")
	}
	approve.Code = outputState(target).Approval
	if err := member.owner.command(approve); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return streams.Load() == 1 })
	approve.On = false
	if err := member.owner.command(approve); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { tick(); return streams.Load() == 0 && outputState(h).Status == "available" })
	if lockedMAC(h) != laptop || !outputState(target).Enabled {
		t.Fatal("stereo changed media lock or preference")
	}
	approve.Code, approve.On = outputState(target).Approval, true
	if err := member.owner.command(approve); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return streams.Load() == 1 })
	lock("")
	waitUntil(t, func() bool { tick(); return streams.Load() == 0 && outputState(target).Approval == "" })
}

func TestGroupOutputRelayedRequesterLoss(t *testing.T) {
	target, streams := groupLockSession(t, laptop)
	code := newSyncCode(phone)
	hub := testMember(t, syncFollower(deskBuds), true, code)
	controller := testMember(t, target, false, code)
	requester := testMember(t, syncFollower(target.address), false, code)
	requester.local = phone
	// A third member keeps the shared headset live after the requester goes away.
	observer := testMember(t, syncFollower(target.address), false, code)
	observer.local = ""
	testLink(t, hub, controller)
	conn := testLink(t, hub, requester)
	testLink(t, hub, observer)
	tick := func() { hub.reconcile(); controller.reconcile(); requester.reconcile(); observer.reconcile() }
	waitUntil(t, func() bool { tick(); return state(requester.owner.current).Status == "connected" })
	if err := requester.owner.command(cmdArgs{Action: "lock", Address: target.address, MAC: laptop}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { tick(); return outputState(target).Approval != "" })
	if outputState(observer.owner.current).Approval != "" || outputState(target).Status != "" {
		t.Fatal("lock alone started audio or offered it on another device")
	}
	if err := target.setHandsFree(false); err != nil {
		t.Fatal(err)
	}
	tick()
	if outputState(target).Approval != "" {
		t.Fatal("approval while disabled")
	}
	if err := target.setHandsFree(true); err != nil {
		t.Fatal(err)
	}
	tick()
	token := outputState(target).Approval
	if err := target.approveGroupOutput(token, true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		tick()
		return streams.Load() == 1 && outputState(requester.owner.current).Status == "active"
	})
	conn.Close()
	waitUntil(t, func() bool { tick(); return streams.Load() == 0 && outputState(target).Approval == "" })
	if target.approveGroupOutput(token, true) == nil {
		t.Fatal("stale approval survived requester loss")
	}
}

func TestGroupOutputWatchdogAndLeave(t *testing.T) {
	h, streams := groupLockSession(t, laptop)
	code := newSyncCode(laptop)
	hub := testMember(t, h, true, code)
	client := testMember(t, syncFollower(h.address), false, code)
	client.local = phone
	testLink(t, hub, client)
	tick := func() { hub.reconcile(); client.reconcile() }
	waitUntil(t, func() bool { tick(); return state(client.owner.current).Status == "connected" })
	if err := client.owner.command(cmdArgs{Action: "lock", Address: h.address, MAC: laptop}); err != nil {
		t.Fatal(err)
	}
	for _, leave := range []bool{false, true} {
		waitUntil(t, func() bool { tick(); return outputState(h).Approval != "" })
		token := outputState(h).Approval
		if err := h.approveGroupOutput(token, true); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, func() bool { return streams.Load() == 1 })
		if leave {
			hub.owner.stopSync()
		} else {
			// No inventory ticks. Transport heartbeats alone cannot renew audio.
			h.mu.Lock()
			h.groupOutput.until = time.Now().Add(50 * time.Millisecond)
			h.groupOutput.timer.Reset(50 * time.Millisecond)
			h.mu.Unlock()
		}
		waitUntil(t, func() bool { return streams.Load() == 0 })
		if h.approveGroupOutput(token, true) == nil {
			t.Fatal("expired approval accepted")
		}
	}
}

func TestHandsFreeInputIdentity(t *testing.T) {
	if !matchesInputUID("aa-bb-cc-dd-ee-02:input", laptop) || matchesInputUID(phone+":input", laptop) ||
		matchesInputUID(laptop+":output", laptop) || matchesInputUID("BuiltInMicrophoneDevice", laptop) || matchesInputUID("", "") {
		t.Fatal("input must match only the selected Bluetooth headset")
	}
}

// Exercise inventory deduplication with the host relaying between two
// clients. Audio must survive ordinary idle periods but not a lost link.
func TestGroupOutputIdleRelay(t *testing.T) {
	h, streams := groupLockSession(t, phone)
	code := newSyncCode(phone)
	hub := testMember(t, syncFollower(deskBuds), true, code)
	controller := testMember(t, h, false, code)
	controller.local = phone
	target := syncFollower(h.address)
	receiver := testMember(t, target, false, code)
	testLink(t, hub, controller)
	conn := testLink(t, hub, receiver)
	tick := func() { hub.reconcile(); controller.reconcile(); receiver.reconcile() }
	waitUntil(t, func() bool { tick(); return state(target).Status == "connected" })
	if err := controller.owner.command(cmdArgs{Action: "lock", Address: h.address, MAC: laptop}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { tick(); return outputState(target).Approval != "" })
	token := outputState(target).Approval
	if err := target.approveGroupOutput(token, true); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { tick(); return outputState(h).Status == "active" })
	for end := time.Now().Add(groupOutputTimeout + time.Second); time.Now().Before(end); {
		time.Sleep(450 * time.Millisecond)
		tick()
		if c := outputState(target); c.Status != "active" || c.Approval != token || streams.Load() != 1 {
			t.Fatal("idle lock lost approval")
		}
	}
	conn.Close()
	waitUntil(t, func() bool { tick(); return streams.Load() == 0 && outputState(target).Approval == "" })
}

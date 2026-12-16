package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"sync"
)

var androidServer struct {
	sync.Mutex
	url    string
	hs     *Headset
	group  *headsetGroup
	resume bool
}

//export AMStart
func AMStart(dir *C.char) *C.char {
	androidServer.Lock()
	defer androidServer.Unlock()
	if androidServer.url != "" {
		return C.CString(androidServer.url)
	}
	configDir = C.GoString(dir)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return C.CString("error: " + err.Error())
	}
	cfg := loadConfig()
	hs := configuredHeadset(cfg)
	g := groupFor(hs)
	g.cfg.Sync, g.cfg.Member, g.cfg.Broadcast, g.cfg.UpdateChannel = cfg.Sync, cfg.Member, cfg.Broadcast, cfg.UpdateChannel
	ensureMember(&g.cfg)
	g.startSync()
	g.startGroups()
	androidServer.group = g
	token := rand.Text()
	androidServer.hs = hs
	androidServer.url = "http://" + ln.Addr().String() + "/session/" + token
	go http.Serve(ln, sessionHandler(g.handler(), token))
	return C.CString(androidServer.url)
}

//export AMPause
func AMPause() {
	androidServer.Lock()
	defer androidServer.Unlock()
	if h := androidServer.hs; h != nil {
		g := androidServer.group
		g.edit.Lock()
		defer g.edit.Unlock()
		h.mu.Lock()
		androidServer.resume = h.enabled
		h.mu.Unlock()
		h.disconnect()
		g.stopSync()
	}
}

// Java keeps a foreground service while this is true, so leaving the app
// doesn't drop the Bluetooth group, the headset link or its locks.
//
//export AMBusy
func AMBusy() C.int {
	androidServer.Lock()
	defer androidServer.Unlock()
	h := androidServer.hs
	if h == nil {
		return 0
	}
	g := androidServer.group
	g.edit.Lock()
	grouped := g.cfg.Sync != nil
	g.edit.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	return C.int(btoi(grouped || h.enabled))
}

//export AMResume
func AMResume() {
	androidServer.Lock()
	defer androidServer.Unlock()
	if h := androidServer.hs; h != nil {
		g := androidServer.group
		g.edit.Lock()
		defer g.edit.Unlock()
		h.mu.Lock()
		address, auto := h.address, h.autoReconnect
		h.mu.Unlock()
		g.startSync()
		if androidServer.resume && auto && address != "" {
			h.connect(address)
		}
		androidServer.resume = false
	}
}

// Java owns Android's Activity and window. These desktop hooks are never used.
func runApp(string, bool) {}
func claimInstance() bool { return true }
func alert(string)        {}
func startOnBoot() bool   { return false }
func setStartOnBoot(bool) error {
	return errors.New("start at sign-in is only available on desktop")
}

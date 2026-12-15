// Samsung Galaxy Buds control protocol (Buds Pro and newer), spoken over RFCOMM.
//
// Byte layouts come from GalaxyBudsClient (github.com/timschneeb/GalaxyBudsClient).
//
// Wire frame: 0xFD | size (u16 LE, low 10 bits: id + payload + CRC) | id | payload | CRC-16/XMODEM
// of id+payload (u16 LE) | 0xDD. There's no escaping and no sequence number; settings are
// answered by an ACK message whose payload starts with the ID it acknowledges.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

// 2E73A4AD-332D-41FC-90E2-16BEF06523F2, big-endian.
var budsUUID = [16]byte{0x2E, 0x73, 0xA4, 0xAD, 0x33, 0x2D, 0x41, 0xFC, 0x90, 0xE2, 0x16, 0xBE, 0xF0, 0x65, 0x23, 0xF2}

const (
	budsSOM, budsEOM                                      = 0xFD, 0xDD
	budsSKU, budsAck, budsStatus, budsExtStatus, budsFW   = 0x22, 0x42, 0x60, 0x61, 0x68
	budsNoiseUpdate, budsNoiseControls, budsAmbientVolume = 0x77, 0x78, 0x84
	budsEqualizer, budsManagerInfo                        = 0x86, 0x88
)

var (
	msgBudsSKU     = msg{budsSKU, nil}
	msgBudsManager = msg{budsManagerInfo, []byte{1, 1, 34}} // "Samsung client, Android 14", as Galaxy Wearable sends
)

// Noise-control modes by wire value; "adaptive" is Buds3 and newer.
var budsModes = []string{"off", "nc", "ambient", "adaptive"}

var budsPresets = []string{"Off", "Bass Boost", "Soft", "Dynamic", "Clear", "Treble Boost"}

type budsModel struct {
	sku, name  string
	ambientMax int // highest ambient sound level on the wire; levels start at 0, so 0 = not adjustable
}

// Buds+, Buds Live and the original Buds lay out their status differently and aren't listed.
// The Buds Core (firmware R410XXU0AYI2) ignores both AMBIENT_VOLUME and CUSTOMIZE_AMBIENT_SOUND.
var budsModels = []budsModel{
	{"SM-R190", "Galaxy Buds Pro", 3}, {"SM-R177", "Galaxy Buds2", 2}, {"SM-R510", "Galaxy Buds2 Pro", 2},
	{"SM-R400N", "Galaxy Buds FE", 2}, {"SM-R410", "Galaxy Buds Core", 0}, {"SM-R420", "Galaxy Buds3 FE", 2},
	{"SM-R530", "Galaxy Buds3", 2}, {"SM-R630", "Galaxy Buds3 Pro", 2}, {"SM-R540", "Galaxy Buds4", 2},
	{"SM-R640", "Galaxy Buds4 Pro", 4},
}

func crc16(data []byte) (crc uint16) {
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func budsFrame(id byte, payload []byte) []byte {
	body := append([]byte{id}, payload...)
	out := binary.LittleEndian.AppendUint16([]byte{budsSOM}, uint16(len(body)+2))
	out = binary.LittleEndian.AppendUint16(append(out, body...), crc16(body))
	return append(out, budsEOM)
}

// budsDeframer turns a byte stream into packets (kind = message ID), dropping corrupt frames.
//
// ponytail: a corrupt length holds back later frames until that many bytes (at most ~1 KB) have
// arrived; RFCOMM's own checksum makes that rare. A read deadline would bound it.
type budsDeframer struct{ buf []byte }

func (d *budsDeframer) feed(data []byte) (out []packet) {
	d.buf = append(d.buf, data...)
	for {
		start := bytes.IndexByte(d.buf, budsSOM)
		if start < 0 {
			d.buf = d.buf[:0]
			return out
		}
		d.buf = d.buf[start:]
		if len(d.buf) < 3 {
			return out
		}
		size := int(binary.LittleEndian.Uint16(d.buf[1:3]) & 0x3FF)
		if size >= 3 && len(d.buf) < size+4 {
			return out
		}
		if size < 3 || d.buf[size+3] != budsEOM || crc16(d.buf[3:size+1]) != binary.LittleEndian.Uint16(d.buf[size+1:]) {
			d.buf = d.buf[1:] // not a frame start after all: resync on the next 0xFD
			continue
		}
		out = append(out, packet{kind: d.buf[3], payload: slices.Clone(d.buf[4 : size+1])})
		d.buf = d.buf[size+4:]
	}
}

// budsApply folds one message from the earbuds into the state. Unknown messages are ignored.
func (s *State) budsApply(id byte, p []byte) {
	switch {
	case id == budsExtStatus && len(p) >= 13:
		s.Battery, s.budsPlace = budsBattery(p[2], p[3], p[6], p[7]), p[6]
		s.EQ = &EQ{Preset: int(p[9])}
		s.budsNoise(int(p[12]), -1)
		if len(p) >= 29 {
			s.budsNoise(-1, int(p[23]))
			s.budsOneBud = p[28] == 1 // "noise controls with one earbud"; Buds2 and newer
		}
	case id == budsStatus && len(p) >= 7:
		s.Battery, s.budsPlace = budsBattery(p[1], p[2], p[5], p[6]), p[5]
	case id == budsNoiseUpdate && len(p) >= 1:
		s.budsNoise(int(p[0]), -1)
	case id == budsAck && len(p) >= 2:
		switch p[0] {
		case budsNoiseControls:
			s.budsNoise(int(p[1]), -1)
			// The buds accept the mode but don't switch to it.
			if p[1] != 0 && s.budsPlace != 0x11 && !s.budsOneBud && (s.buds == nil || s.buds.sku != "SM-R190") {
				s.notice("Noise control works with both earbuds in. Galaxy Wearable can allow it with one.")
			}
		case budsAmbientVolume:
			s.budsNoise(-1, int(p[1]))
		case budsEqualizer:
			s.EQ = &EQ{Preset: int(p[1])}
		}
	case id == budsSKU && len(p) >= 14: // left earbud's SKU, then the right's
		for i, m := range budsModels {
			if strings.HasPrefix(string(p[:14]), m.sku) {
				s.buds, s.Model = &budsModels[i], m.name
				s.budsNoise(-1, -1)
			}
		}
	case id == budsFW && len(p) >= 3: // pushed on connect: 2 bytes, then each earbud's build in 20 NUL-padded bytes
		s.Firmware = string(bytes.TrimRight(cut(p, 2, 20), "\x00"))
	}
}

// budsNoise updates the noise mode and/or the wire ambient level; -1 leaves one as it is. The
// dashboard's levels start at 1, so they're the wire level + 1.
func (s *State) budsNoise(mode, level int) {
	if s.Noise == nil {
		s.Noise = &Noise{Mode: "off", Level: 1, NoVoice: true}
	}
	if mode >= 0 {
		s.Noise.Mode = "unknown"
		if mode < len(budsModes) {
			s.Noise.Mode = budsModes[mode]
		}
	}
	if level >= 0 {
		s.Noise.Level = level + 1
	}
	s.Noise.Max = 3 // wire 0-2, what most models have
	if s.buds != nil {
		s.Noise.Max = s.buds.ambientMax + 1
	}
}

// budsBattery reads levels (0 = earbud not connected) and the placement byte (left in the high
// nibble: 1 wearing, 2 idle, 3 in the case, 4 in the closed case).
//
// ponytail: "charging" means every connected earbud sits in the case, so buds in a flat case read
// as charging too; the exact charging bits are model-specific (STATUS_UPDATED byte 7 on Buds2+).
func budsBattery(l, r, place, c byte) *Battery {
	if l == 0 && r == 0 {
		return nil
	}
	inCase := func(level, p byte) bool { return level == 0 || p == 3 || p == 4 }
	b := &Battery{Level: int(min(l, r)), Left: int(l), Right: int(r), Charging: inCase(l, place>>4) && inCase(r, place&15)}
	if l == 0 || r == 0 {
		b.Level = int(max(l, r))
	}
	if c <= 100 {
		b.Case = int(c)
	}
	return b
}

// ---- session ----------------------------------------------------------------------------------

func (h *Headset) budsHandle(l io.ReadWriteCloser, p packet) {
	h.mu.Lock()
	h.state.budsApply(p.kind, p.payload)
	answered := p.kind == h.want || p.kind == budsAck && len(p.payload) > 0 && p.payload[0] == h.want
	h.mu.Unlock()
	if answered {
		poke(h.ack)
	}
	if p.kind == budsExtStatus {
		h.write(l, budsFrame(msgBudsManager.kind, msgBudsManager.payload))
	}
}

func (h *Headset) budsInit(l io.ReadWriteCloser) {
	// The earbuds announce their status as soon as the link opens; there's no query for it.
	if !h.waitFor(6*time.Second, func(s *State) bool { return s.EQ != nil }) {
		h.fail(l, "Earbuds didn't send their status")
		return
	}
	// Buds+ and Buds Live share the service but not the status layout: the SKU tells them apart
	// (Buds+ don't answer at all).
	h.request(msgBudsSKU, 1)
	h.mu.Lock()
	known := h.state.buds != nil
	if h.link == l && known {
		h.state.Status = "connected"
	}
	h.mu.Unlock()
	if !known {
		h.fail(l, "These Galaxy Buds aren't supported; AudioMux works with Buds Pro and newer")
	}
}

func (h *Headset) budsCommand(a cmdArgs) error {
	h.mu.Lock()
	var n *Noise // a copy: incoming messages update h.state.Noise in place
	levels := 3
	if h.state.Noise != nil {
		c := *h.state.Noise
		n, levels = &c, c.Max
	}
	h.mu.Unlock()
	switch a.Action {
	case "noise":
		mode := slices.Index(budsModes[:3], a.Mode)
		if mode < 0 {
			return errors.New("mode must be nc, ambient or off")
		}
		lv, err := inRange(a.Level, 1, levels, "ambient level")
		if err != nil {
			return err
		}
		var msgs []msg
		if n == nil || n.Mode != a.Mode {
			msgs = append(msgs, msg{budsNoiseControls, []byte{byte(mode)}})
		}
		if levels > 1 && (n == nil || n.Level != a.Level) {
			msgs = append(msgs, msg{budsAmbientVolume, []byte{lv - 1}})
		}
		return h.do(msgs...)
	case "eq_preset":
		if a.Preset < 0 || a.Preset >= len(budsPresets) {
			return errors.New("unknown equalizer preset")
		}
		return h.do(msg{budsEqualizer, []byte{byte(a.Preset)}})
	case "refresh":
		return h.do(msgBudsSKU)
	}
	return errors.New("these earbuds don't support that")
}

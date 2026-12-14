// Sony "MDR v2" control protocol, spoken over RFCOMM by the WH-CH720N and newer models.
//
// Byte layouts come from the reverse-engineering work in Gadgetbridge
// (codeberg.org/Freeyourgadget/Gadgetbridge) and mos9527/SonyHeadphonesClient.
//
// Wire frame: 0x3E | type | seq | len (u32 BE) | payload | checksum | 0x3C, with 0x3C/0x3D/0x3E
// inside the frame escaped as 0x3D, (byte & 0xEF). Every COMMAND frame is answered by an ACK
// carrying the sequence number the sender must use next.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// 956C7B26-D49A-4BA8-B03F-B17D393CB6E2, big-endian.
var serviceUUID = [16]byte{0x95, 0x6C, 0x7B, 0x26, 0xD4, 0x9A, 0x4B, 0xA8, 0xB0, 0x3F, 0xB1, 0x7D, 0x39, 0x3C, 0xB6, 0xE2}

const (
	frameStart, frameEnd, frameEsc = 0x3E, 0x3C, 0x3D
	// kindCmd1 = function table 1, kindCmd2 = table 2 (peripherals).
	kindAck, kindCmd1, kindCmd2 = 0x01, 0x0C, 0x0E
)

type msg struct {
	kind    byte
	payload []byte
}

var (
	msgInit      = msg{kindCmd1, []byte{0x00, 0x00}}
	msgModel     = msg{kindCmd1, []byte{0x04, 0x01}}
	msgFirmware  = msg{kindCmd1, []byte{0x04, 0x02}}
	msgBattery   = msg{kindCmd1, []byte{0x22, 0x00}}
	msgCodec     = msg{kindCmd1, []byte{0x12, 0x02}}
	msgEQ        = msg{kindCmd1, []byte{0x56, 0x00}}
	msgPowerOff  = msg{kindCmd1, []byte{0x24, 0x03, 0x01}}
	msgT2Support = msg{kindCmd2, []byte{0x06, 0x00}}
)

var codecs = map[byte]string{0x01: "SBC", 0x02: "AAC", 0x10: "LDAC", 0x20: "aptX", 0x21: "aptX HD", 0x30: "LC3"}

var eqPresets = map[int]string{
	0x00: "Off", 0x10: "Bright", 0x11: "Excited", 0x12: "Mellow", 0x13: "Relaxed",
	0x14: "Vocal", 0x15: "Treble Boost", 0x16: "Bass Boost", 0x17: "Speech",
	0xA0: "Manual", 0xA1: "Custom 1", 0xA2: "Custom 2",
}

// Table-2 peripheral "inquired type": 0x00 = classic BT list, 0x02 = list with class-of-device.
var deviceActions = map[string]byte{"disconnect": 0x00, "connect": 0x01, "unpair": 0x02}

var peripheralResults = map[byte]string{
	0x00: "Disconnected", 0x01: "Disconnect failed", 0x02: "Disconnecting…", 0x03: "Headset busy",
	0x10: "Connected", 0x11: "Connection failed", 0x12: "Connecting…", 0x13: "Headset busy",
	0x20: "Unpaired", 0x21: "Unpair failed", 0x22: "Unpairing…", 0x23: "Headset busy",
}

var switchResults = map[byte]string{
	0x00: "Playback switched", 0x01: "Switch failed", 0x02: "Can't switch during a call",
	0x03: "That device isn't streaming audio", 0x04: "Voice assistant is active",
}

var macRe = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)

func checkMAC(mac string) error {
	if !macRe.MatchString(mac) {
		return errors.New("invalid Bluetooth address")
	}
	return nil
}

func frame(kind, seq byte, payload []byte) []byte {
	body := append([]byte{kind, seq}, binary.BigEndian.AppendUint32(nil, uint32(len(payload)))...)
	body = append(body, payload...)
	var sum byte
	for _, b := range body {
		sum += b
	}
	out := []byte{frameStart}
	for _, b := range append(body, sum) {
		if b == frameStart || b == frameEnd || b == frameEsc {
			out = append(out, frameEsc, b&0xEF)
		} else {
			out = append(out, b)
		}
	}
	return append(out, frameEnd)
}

type packet struct {
	kind, seq byte
	payload   []byte
}

// deframer turns a byte stream into packets, dropping corrupt frames.
type deframer struct{ buf []byte }

func (d *deframer) feed(data []byte) (out []packet) {
	d.buf = append(d.buf, data...)
	for {
		start := bytes.IndexByte(d.buf, frameStart)
		if start < 0 {
			d.buf = d.buf[:0]
			return out
		}
		end := bytes.IndexByte(d.buf[start+1:], frameEnd)
		if end < 0 {
			d.buf = d.buf[start:]
			return out
		}
		raw := d.buf[start+1 : start+1+end]
		d.buf = d.buf[start+2+end:]
		if p, ok := parse(raw); ok {
			out = append(out, p)
		}
	}
}

func parse(raw []byte) (packet, bool) {
	body := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b == frameEsc {
			i++
			b = 0x10
			if i < len(raw) {
				b |= raw[i]
			}
		}
		body = append(body, b)
	}
	if len(body) < 7 {
		return packet{}, false
	}
	var sum byte
	for _, b := range body[:len(body)-1] {
		sum += b
	}
	payload := body[6 : len(body)-1]
	if sum != body[len(body)-1] || binary.BigEndian.Uint32(body[2:6]) != uint32(len(payload)) {
		return packet{}, false
	}
	return packet{body[0], body[1], payload}, true
}

func inRange(v, lo, hi int, name string) (byte, error) {
	if v < lo || v > hi {
		return 0, fmt.Errorf("%s must be between %d and %d", name, lo, hi)
	}
	return byte(v), nil
}

func b2i(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// Noise-control sub-types: some firmware answers 0x15, the WH-CH720N on 1.1.x only answers
// 0x17. Both use the same payload layout, so query both and reuse whichever replies.
var noiseSubs = []byte{0x15, 0x17}

func getNoise(sub byte) msg { return msg{kindCmd1, []byte{0x66, sub}} }

func setNoise(sub byte, mode string, level int, voice bool) (msg, error) {
	if mode != "nc" && mode != "ambient" && mode != "off" {
		return msg{}, errors.New("mode must be nc, ambient or off")
	}
	lv, err := inRange(level, 0, 20, "ambient level")
	return msg{kindCmd1, []byte{0x68, sub, 0x01, b2i(mode != "off"), b2i(mode == "ambient"), b2i(voice), lv}}, err
}

func setEQPreset(preset int) (msg, error) {
	if _, ok := eqPresets[preset]; !ok {
		return msg{}, errors.New("unknown equalizer preset")
	}
	return msg{kindCmd1, []byte{0x58, 0x00, byte(preset), 0x00}}, nil
}

func setEQBands(bass int, bands []int) (msg, error) {
	if len(bands) != 5 {
		return msg{}, errors.New("bands must be a list of 5 values")
	}
	p := []byte{0x58, 0x00, 0xA0, 0x06}
	for _, v := range append([]int{bass}, bands...) {
		b, err := inRange(v, -10, 10, "band")
		if err != nil {
			return msg{}, err
		}
		p = append(p, b+10)
	}
	return msg{kindCmd1, p}, nil
}

func getDevices(kind byte) msg          { return msg{kindCmd2, []byte{0x36, kind}} }
func getPairing(kind byte) msg          { return msg{kindCmd2, []byte{0x32, kind}} }
func setPairing(kind byte, on bool) msg { return msg{kindCmd2, []byte{0x34, kind, b2i(on), 0x00}} }

func deviceAction(kind byte, action, mac string) (msg, error) {
	a, ok := deviceActions[action]
	if !ok {
		return msg{}, errors.New("unknown device action")
	}
	if err := checkMAC(mac); err != nil {
		return msg{}, err
	}
	return msg{kindCmd2, append([]byte{0x3C, kind, a}, mac...)}, nil
}

// Source switch control (Sound Connect's "Fixing playback device"): with auto-switch off, the
// headset itself keeps playback on the current device instead of handing it to whichever
// connected device starts playing.
var msgGetAutoSwitch = msg{kindCmd2, []byte{0x36, 0x01}}

func setAutoSwitch(on bool) msg { return msg{kindCmd2, []byte{0x38, 0x01, b2i(on)}} }

func switchPlayback(mac string) (msg, error) {
	if err := checkMAC(mac); err != nil {
		return msg{}, err
	}
	return msg{kindCmd2, append([]byte{0x3C, 0x01}, mac...)}, nil
}

type Battery struct {
	Level    int  `json:"level"`
	Charging bool `json:"charging"`
	Left     int  `json:"left,omitempty"` // earbuds only; 0 = not connected
	Right    int  `json:"right,omitempty"`
	Case     int  `json:"case,omitempty"`
}

type Noise struct {
	Mode    string `json:"mode"`
	Voice   bool   `json:"voice"`
	Level   int    `json:"level"`
	Max     int    `json:"max,omitempty"` // highest ambient level; 0 = 20
	NoVoice bool   `json:"no_voice,omitempty"`
}

type EQ struct {
	Preset int   `json:"preset"`
	Bass   int   `json:"bass"`
	Bands  []int `json:"bands"`
}

type Device struct {
	MAC       string `json:"mac"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
	Playing   bool   `json:"playing"`
}

type Notice struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type State struct {
	Kind         string   `json:"kind,omitempty"` // "sony" or "galaxy"
	Status       string   `json:"status"`
	Error        string   `json:"error,omitempty"`
	Model        string   `json:"model,omitempty"`
	Firmware     string   `json:"firmware,omitempty"`
	Codec        string   `json:"codec,omitempty"`
	Battery      *Battery `json:"battery,omitempty"`
	Noise        *Noise   `json:"noise,omitempty"`
	EQ           *EQ      `json:"eq,omitempty"`
	Devices      []Device `json:"devices"` // null until the headset reports its list
	PairingMode  bool     `json:"pairing_mode"`
	Notice       *Notice  `json:"notice,omitempty"`
	NoDeviceList bool     `json:"no_device_list,omitempty"`
	AutoSwitch   *bool    `json:"auto_switch,omitempty"` // nil until known, or unsupported

	fixable        bool      // headset lists source switch control (function 0x31)
	autoSwitchWant *bool     // last requested auto-switch value
	autoSwitchAt   time.Time // bounds retries when a setting is refused
	devicesVersion uint64
	switchVersion  uint64
	table2         *bool      // nil until the init reply arrives
	noiseSub       byte       // noise-control sub-type the headset answered; 0 until known
	peripheral     *byte      // inquired type for table-2 commands; nil until known (or unsupported)
	buds           *budsModel // Galaxy Buds model, from the SKU; nil until known
	budsPlace      byte       // Galaxy Buds placement nibbles, left high; 0x11 = both worn
	budsOneBud     bool       // Galaxy Buds allow noise control with one earbud in
}

// cut returns p[from:from+n] clipped to p's bounds.
func cut(p []byte, from, n int) []byte {
	from, end := min(from, len(p)), min(from+n, len(p))
	return p[from:end]
}

// apply folds one reply/notification payload into the state. Unknown messages are ignored.
func (s *State) apply(kind byte, p []byte) {
	if len(p) < 2 {
		return
	}
	op, sub := p[0], p[1]
	switch kind {
	case kindCmd1:
		switch {
		case op == 0x01 && len(p) >= 8:
			t := p[7] == 0x00
			s.table2, s.NoDeviceList = &t, !t
		case op == 0x05 && (sub == 0x01 || sub == 0x02) && len(p) >= 3:
			v := string(cut(p, 3, int(p[2])))
			if sub == 0x01 {
				s.Model = v
			} else {
				s.Firmware = v
			}
		case (op == 0x23 || op == 0x25) && (sub == 0x00 || sub == 0x08) && len(p) >= 4:
			s.Battery = &Battery{Level: int(p[2]), Charging: p[3] == 0x01}
		case (op == 0x13 || op == 0x15) && sub == 0x02 && len(p) >= 3:
			s.Codec = codecs[p[2]]
			if s.Codec == "" {
				s.Codec = "Unknown"
			}
		case (op == 0x67 || op == 0x69) && slices.Contains(noiseSubs, sub) && len(p) >= 7:
			s.noiseSub = sub
			mode := "nc"
			if p[3] == 0 {
				mode = "off"
			} else if p[4] == 1 {
				mode = "ambient"
			}
			s.Noise = &Noise{Mode: mode, Voice: p[len(p)-2] == 1, Level: int(p[len(p)-1])}
		case (op == 0x57 || op == 0x59) && sub == 0x00 && len(p) >= 10 && p[3] == 6:
			v := make([]int, 6)
			for i := range v {
				v[i] = int(p[4+i]) - 10
			}
			s.EQ = &EQ{int(p[2]), v[0], v[1:]}
		}
	case kindCmd2:
		switch {
		case op == 0x07 && len(p) >= 3:
			var k *byte
			funcs := cut(p, 3, 2*int(p[2]))
			for i := 0; i < len(funcs); i += 2 {
				switch funcs[i] {
				case 0x32, 0x33:
					k = new(byte(0x02))
				case 0x30:
					if k == nil {
						k = new(byte(0x00))
					}
				case 0x31:
					s.fixable = true
				}
			}
			s.peripheral, s.NoDeviceList = k, k == nil
		case (op == 0x37 || op == 0x39) && (sub == 0x00 || sub == 0x02):
			if devs, ok := parseDevices(p, sub == 0x02); ok {
				s.Devices = devs
				s.devicesVersion++
			}
		case (op == 0x37 || op == 0x39) && sub == 0x01 && len(p) >= 3:
			s.AutoSwitch = new(p[2] != 0)
			s.switchVersion++
		case (op == 0x33 || op == 0x35) && (sub == 0x00 || sub == 0x02) && len(p) >= 4:
			s.PairingMode = p[2] == 0x01 && p[3] == 0x00
		case op == 0x3D && (sub == 0x00 || sub == 0x02) && len(p) >= 4:
			s.notice(peripheralResults[p[3]])
		case op == 0x3D && sub == 0x01 && len(p) >= 3:
			s.notice(switchResults[p[2]])
			if p[2] == 0x00 {
				target := string(cut(p, 3, 17))
				for i := range s.Devices {
					s.Devices[i].Playing = s.Devices[i].MAC == target
				}
			}
		}
	}
}

func parseDevices(p []byte, withClass bool) ([]Device, bool) {
	if len(p) < 3 {
		return nil, false
	}
	devs, slots, i := []Device{}, []byte{}, 3
	for range int(p[2]) {
		if i+18 > len(p) {
			return nil, false
		}
		mac, status := strings.ToUpper(string(p[i:i+17])), p[i+17]
		i += 18
		if withClass {
			i += 3
		}
		if i >= len(p) || i+1+int(p[i]) > len(p) {
			return nil, false
		}
		name := string(p[i+1 : i+1+int(p[i])])
		i += 1 + int(p[i])
		devs, slots = append(devs, Device{MAC: mac, Name: name, Connected: status != 0}), append(slots, status)
	}
	var playback byte
	if i < len(p) {
		playback = p[i]
	}
	for k := range devs {
		devs[k].Playing = devs[k].Connected && slots[k] == playback
	}
	return devs, true
}

func (s *State) notice(text string) {
	if text == "" {
		text = "Done"
	}
	id := 1
	if s.Notice != nil {
		id = s.Notice.ID + 1
	}
	s.Notice = &Notice{id, text}
}

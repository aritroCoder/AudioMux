package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Group audio travels as packets: codec, the source sampling rate, then
// interleaved stereo. A packet without samples is a keepalive.
const (
	codecPCM16     = 1 // full rate, for the local network
	codecADPCM     = 2 // IMA ADPCM at half rate, small enough for the Bluetooth sync link
	streamRate     = 48000
	maxAudioPacket = 8 << 10
	packetFrames   = 1024
	audioHeader    = 5
)

var imaIndex = [16]int32{-1, -1, -1, -1, 2, 4, 6, 8, -1, -1, -1, -1, 2, 4, 6, 8}
var imaStep = [89]int32{7, 8, 9, 10, 11, 12, 13, 14, 16, 17, 19, 21, 23, 25, 28, 31, 34, 37, 41, 45, 50, 55, 60, 66, 73,
	80, 88, 97, 107, 118, 130, 143, 157, 173, 190, 209, 230, 253, 279, 307, 337, 371, 408, 449, 494, 544, 598, 658, 724,
	796, 876, 963, 1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066, 2272, 2499, 2749, 3024, 3327, 3660, 4026, 4428, 4871,
	5358, 5894, 6484, 7132, 7845, 8630, 9493, 10442, 11487, 12635, 13899, 15289, 16818, 18500, 20350, 22385, 24623, 27086,
	29794, 32767}

type adpcmState struct{ pred, index int32 }

func (s *adpcmState) step(code byte) {
	step := imaStep[s.index]
	diff := step >> 3
	if code&4 != 0 {
		diff += step
	}
	if code&2 != 0 {
		diff += step >> 1
	}
	if code&1 != 0 {
		diff += step >> 2
	}
	if code&8 != 0 {
		diff = -diff
	}
	s.pred = min(32767, max(-32768, s.pred+diff))
	s.index = min(88, max(0, s.index+imaIndex[code]))
}

func (s *adpcmState) encode(x int32) byte {
	step, diff := imaStep[s.index], x-s.pred
	var code byte
	if diff < 0 {
		code, diff = 8, -diff
	}
	for bit := byte(4); bit > 0; bit >>= 1 {
		if diff >= step {
			code |= bit
			diff -= step
		}
		step >>= 1
	}
	s.step(code)
	return code
}

func pcm16(v float32) int32 { return int32(math.Round(float64(min(1, max(-1, v)) * 32767))) }

func packetHeader(codec byte, hz int, size int) []byte {
	b := make([]byte, audioHeader, audioHeader+size)
	b[0] = codec
	binary.BigEndian.PutUint32(b[1:], uint32(hz))
	return b
}

func encodePCM16(samples []float32, hz int) []byte {
	b := packetHeader(codecPCM16, hz, len(samples)*2)
	for _, v := range samples {
		b = binary.LittleEndian.AppendUint16(b, uint16(pcm16(v)))
	}
	return b
}

// The header carries the encoder state, so any packet can start a stream.
func encodeADPCM(st *[2]adpcmState, samples []float32, hz int) []byte {
	b := packetHeader(codecADPCM, hz, 6+len(samples)/2)
	for c := range st {
		b = binary.LittleEndian.AppendUint16(b, uint16(int16(st[c].pred)))
		b = append(b, byte(st[c].index))
	}
	for i := 0; i+1 < len(samples); i += 2 {
		b = append(b, st[0].encode(pcm16(samples[i]))|st[1].encode(pcm16(samples[i+1]))<<4)
	}
	return b
}

// decodeAudio appends the packet's stereo samples and returns its rate.
func decodeAudio(dst []float32, pkt []byte) ([]float32, int, error) {
	if len(pkt) < audioHeader || len(pkt) > maxAudioPacket {
		return dst, 0, errors.New("invalid audio packet")
	}
	hz, data := int(binary.BigEndian.Uint32(pkt[1:])), pkt[audioHeader:]
	if hz < 4000 || hz > 384000 {
		return dst, 0, errors.New("invalid audio rate")
	}
	switch {
	case len(data) == 0:
	case pkt[0] == codecPCM16 && len(data)%4 == 0:
		for i := 0; i < len(data); i += 2 {
			dst = append(dst, float32(int16(binary.LittleEndian.Uint16(data[i:])))/32768)
		}
	case pkt[0] == codecADPCM && len(data) >= 6:
		var st [2]adpcmState
		for c := range st {
			st[c] = adpcmState{int32(int16(binary.LittleEndian.Uint16(data[c*3:]))), int32(data[c*3+2])}
			if st[c].index > 88 {
				return dst, 0, errors.New("invalid audio packet")
			}
		}
		for _, v := range data[6:] {
			st[0].step(v & 15)
			st[1].step(v >> 4)
			dst = append(dst, float32(st[0].pred)/32768, float32(st[1].pred)/32768)
		}
	default:
		return dst, 0, errors.New("invalid audio packet")
	}
	return dst, hz, nil
}

// One subscriber per remote listener. Send never blocks the capture thread.
type audioSub struct {
	codec byte
	send  func([]byte)
}

// The hub fans the source computer's capture out to other members.
type audioHub struct {
	mu      sync.Mutex
	subs    []*audioSub
	changed chan struct{} // wakes the capture worker when listeners come and go

	// Owned by the capture thread.
	adpcm  [2]adpcmState
	odd    []float32
	halved []float32
}

func (h *audioHub) subscribe(codec byte, send func([]byte)) *audioSub {
	s := &audioSub{codec, send}
	h.mu.Lock()
	h.subs = append(h.subs, s)
	h.mu.Unlock()
	poke(h.changed)
	return s
}

func (h *audioHub) unsubscribe(s *audioSub) {
	h.mu.Lock()
	h.subs = slices.DeleteFunc(h.subs, func(o *audioSub) bool { return o == s })
	h.mu.Unlock()
	poke(h.changed)
}

func (h *audioHub) active() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs) > 0
}

func (h *audioHub) listeners() []*audioSub {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.subs)
}

// Samples are borrowed from the capture device. Encode before returning.
func (h *audioHub) publish(samples []float32, hz int) {
	subs := h.listeners()
	if len(subs) == 0 {
		return
	}
	var pcm, adpcm bool
	for _, s := range subs {
		pcm, adpcm = pcm || s.codec == codecPCM16, adpcm || s.codec == codecADPCM
	}
	h.halved = h.halved[:0]
	if adpcm {
		// Average frame pairs, carrying an odd frame into the next packet.
		for _, v := range samples {
			h.odd = append(h.odd, v)
			if len(h.odd) == 4 {
				h.halved = append(h.halved, (h.odd[0]+h.odd[2])/2, (h.odd[1]+h.odd[3])/2)
				h.odd = h.odd[:0]
			}
		}
	}
	if !pcm {
		samples = nil
	}
	halved := h.halved
	for len(samples) > 0 || len(halved) > 0 {
		var pkts [3][]byte
		if n := min(len(samples), packetFrames*2); n > 0 {
			pkts[codecPCM16], samples = encodePCM16(samples[:n], hz), samples[n:]
		}
		if n := min(len(halved), packetFrames*2); n > 0 {
			pkts[codecADPCM], halved = encodeADPCM(&h.adpcm, halved[:n], hz/2), halved[n:]
		}
		for _, s := range subs {
			if pkt := pkts[s.codec]; pkt != nil {
				s.send(pkt)
			}
		}
	}
}

// Keep Bluetooth listeners from timing out while the source is silent.
func (h *audioHub) ping() {
	for _, s := range h.listeners() {
		s.send(packetHeader(s.codec, streamRate, 0))
	}
}

// A receiver's input. Packets from either transport are resampled to the
// rate every output accepts, then played through an ordinary session.
type netInput struct {
	mu    sync.Mutex
	buf   []float32
	spare []float32
	last  time.Time // any packet, including keepalives
	link  string
	lan   atomic.Bool // a LAN stream is connected: ignore Bluetooth copies
	// Linear resampler state.
	hz    int
	phase float64
	prev  [2]float32
	tmp   []float32
}

var errAudioLost = errors.New("audio stream interrupted")

func (n *netInput) push(pkt []byte, link string) error {
	if link == "bluetooth" && n.lan.Load() {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var hz int
	var err error
	n.tmp, hz, err = decodeAudio(n.tmp[:0], pkt)
	if err != nil {
		return err
	}
	n.last = time.Now()
	if len(n.tmp) == 0 {
		return nil
	}
	if link != n.link || hz != n.hz {
		n.link, n.hz, n.phase, n.prev = link, hz, 0, [2]float32{}
	}
	if hz == streamRate {
		n.buf = append(n.buf, n.tmp...)
	} else {
		x, step, pos := n.tmp, float64(hz)/streamRate, n.phase
		frames := len(x) / 2
		for ; pos < float64(frames); pos += step {
			i := int(pos)
			t := float32(pos - float64(i))
			for c := 0; c < 2; c++ {
				a := n.prev[c]
				if i > 0 {
					a = x[(i-1)*2+c]
				}
				n.buf = append(n.buf, a+(x[i*2+c]-a)*t)
			}
		}
		if frames > 0 {
			n.phase = pos - float64(frames)
			n.prev = [2]float32{x[len(x)-2], x[len(x)-1]}
		}
	}
	if extra := len(n.buf) - streamRate*2; extra > 0 {
		n.buf = n.buf[:copy(n.buf, n.buf[extra:])]
	}
	return nil
}

func (n *netInput) alive() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Since(n.last) < 5*time.Second
}

func (n *netInput) transport() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if time.Since(n.last) >= 5*time.Second {
		return ""
	}
	return n.link
}

func (*netInput) rate() int { return streamRate }
func (*netInput) close()    {}

func (n *netInput) read(push func([]float32)) error {
	n.mu.Lock()
	if time.Since(n.last) >= 5*time.Second {
		n.buf = n.buf[:0]
		n.mu.Unlock()
		return errAudioLost
	}
	data := n.buf
	n.buf, n.spare = n.spare[:0], data
	n.mu.Unlock()
	if len(data) > 0 {
		push(data)
	}
	return nil
}

// Group members trust each other through the group code. Audio uses its
// own identities, so a sync certificate is never accepted as an audio peer.
func audioTLS(code string, serving bool) (*tls.Config, error) {
	key := sha256.Sum256([]byte("audiomux-audio-v1/" + code))
	cfg, err := peerTLS(key[:], serving)
	if err != nil {
		return nil, err
	}
	cfg.NextProtos = []string{"audiomux-audio/1"}
	return cfg, nil
}

// Only listeners on the same private network may connect.
func lanAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast()
}

func lanAddresses(port int) []string {
	var out []string
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if ip := p.Addr(); err == nil && ip.Is4() && ip.IsPrivate() && len(out) < 4 {
				out = append(out, netip.AddrPortFrom(ip, uint16(port)).String())
			}
		}
	}
	return out
}

func validStream(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	return err == nil && ap.Port() != 0 && lanAddr(ap.Addr())
}

func writeAudio(w io.Writer, pkt []byte) error {
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(pkt))), pkt...))
	return err
}

func readAudio(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(size[:]))
	if n < audioHeader || n > maxAudioPacket {
		return nil, errors.New("invalid audio packet")
	}
	pkt := make([]byte, n)
	_, err := io.ReadFull(r, pkt)
	return pkt, err
}

// The source computer serves its group's audio on the local network.
type audioServer struct {
	ln     net.Listener
	code   string
	port   int
	cancel context.CancelFunc
	group  atomic.Value // string: the group currently served
}

func startAudioServer(code, group string, hub *audioHub) (*audioServer, error) {
	cfg, err := audioTLS(code, true)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	sv := &audioServer{ln: ln, code: code, cancel: cancel, port: ln.Addr().(*net.TCPAddr).Port}
	sv.group.Store(group)
	context.AfterFunc(ctx, func() { ln.Close() })
	slots := make(chan struct{}, 8)
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				time.Sleep(100 * time.Millisecond)
				continue
			}
			select {
			case slots <- struct{}{}:
				go func() { defer func() { <-slots }(); sv.handle(ctx, raw, cfg, hub) }()
			default:
				raw.Close()
			}
		}
	}()
	return sv, nil
}

func (sv *audioServer) stop() { sv.cancel() }

func (sv *audioServer) handle(ctx context.Context, raw net.Conn, cfg *tls.Config, hub *audioHub) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer raw.Close()
	context.AfterFunc(ctx, func() { raw.Close() })
	if ap, err := netip.ParseAddrPort(raw.RemoteAddr().String()); err != nil || !lanAddr(ap.Addr()) {
		return
	}
	conn := tls.Server(raw, cfg)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	var size [1]byte
	if conn.HandshakeContext(ctx) != nil {
		return
	}
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	id := make([]byte, size[0])
	if _, err := io.ReadFull(conn, id); err != nil || string(id) != sv.group.Load().(string) {
		return
	}
	conn.SetDeadline(time.Time{})
	queue := make(chan []byte, 64)
	sub := hub.subscribe(codecPCM16, func(pkt []byte) {
		select {
		case queue <- pkt:
		default:
		}
	})
	defer hub.unsubscribe(sub)
	go func() { io.Copy(io.Discard, conn); cancel() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		var pkt []byte
		select {
		case <-ctx.Done():
			return
		case pkt = <-queue:
		case <-tick.C:
			if sv.group.Load().(string) != string(id) {
				return
			}
			pkt = packetHeader(codecPCM16, streamRate, 0)
		}
		conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if writeAudio(conn, pkt) != nil {
			return
		}
	}
}

// A receiver plays one remote group on this computer's audio devices. It
// prefers the local network and asks for Bluetooth while that is down.
type audioReceiver struct {
	in     netInput
	code   string
	source string // member ID, replaced together with the receiver
	cancel context.CancelFunc
	mu     sync.Mutex
	addrs  []string
}

func startAudioReceiver(code, group string, addrs []string) *audioReceiver {
	ctx, cancel := context.WithCancel(context.Background())
	rc := &audioReceiver{code: code, cancel: cancel, addrs: addrs}
	go rc.run(ctx, code, group)
	return rc
}

func (rc *audioReceiver) setAddresses(addrs []string) {
	rc.mu.Lock()
	rc.addrs = addrs
	rc.mu.Unlock()
}

func (rc *audioReceiver) run(ctx context.Context, code, group string) {
	cfg, err := audioTLS(code, false)
	if err != nil {
		return
	}
	for ctx.Err() == nil {
		rc.mu.Lock()
		addrs := rc.addrs
		rc.mu.Unlock()
		for _, addr := range addrs {
			if ctx.Err() == nil {
				rc.stream(ctx, cfg, addr, group)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
}

func (rc *audioReceiver) stream(ctx context.Context, cfg *tls.Config, addr, group string) {
	d := net.Dialer{Timeout: 2 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn := tls.Client(raw, cfg)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if conn.HandshakeContext(ctx) != nil {
		return
	}
	if _, err := conn.Write(append([]byte{byte(len(group))}, group...)); err != nil {
		return
	}
	defer rc.in.lan.Store(false)
	for {
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		pkt, err := readAudio(conn)
		if err != nil || rc.in.push(pkt, "lan") != nil {
			return
		}
		rc.in.lan.Store(true)
	}
}

func (rc *audioReceiver) stop() { rc.cancel() }

// Bluetooth audio frames name their group and source member, so a receiver
// ignores a former source after the group changes. The high bit of the
// frame size distinguishes them from JSON sync frames.
const audioFrameFlag = 1 << 31

func audioFrame(group, source string, pkt []byte) []byte {
	b := make([]byte, 0, 6+len(group)+len(source)+len(pkt))
	b = binary.BigEndian.AppendUint32(b, uint32(2+len(group)+len(source)+len(pkt))|audioFrameFlag)
	b = append(append(b, byte(len(group))), group...)
	b = append(append(b, byte(len(source))), source...)
	return append(b, pkt...)
}

func parseAudioFrame(data []byte) (group, source string, pkt []byte, ok bool) {
	field := func() string {
		if len(data) < 1 || len(data) < 1+int(data[0]) {
			return ""
		}
		s := string(data[1 : 1+data[0]])
		data = data[1+data[0]:]
		return s
	}
	group, source = field(), field()
	return group, source, data, validID(group) && validID(source)
}

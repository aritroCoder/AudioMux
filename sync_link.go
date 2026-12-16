package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"slices"
	"sync"
	"time"
)

// AudioMux has its own service. Never put app traffic on a headset's control channel.
var syncUUID = [16]byte{0xd7, 0x0a, 0xa4, 0x24, 0x8d, 0xfe, 0x47, 0x3b, 0xb1, 0x70, 0x6e, 0xae, 0xb2, 0xff, 0x08, 0xc5}

const (
	syncTimeout  = 8 * time.Second
	maxSyncFrame = 64 << 10
	// Raise when members need each other's new sync behavior. Older builds omit it.
	syncProtocol = 1
)

var (
	syncRequestTimeout = 20 * time.Second
	errSyncTimeout     = errors.New("The other computer didn't answer in time. Try again")
	errSyncBusy        = errors.New("The other computer is still finishing the previous command. Try again")
)

// Native RFCOMM streams unblock reads on Close. The watchdog also covers
// transports without OS deadlines, including Android's BluetoothSocket.
type radioConn struct{ io.ReadWriteCloser }

func (radioConn) LocalAddr() net.Addr              { return nil }
func (radioConn) RemoteAddr() net.Addr             { return nil }
func (radioConn) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (radioConn) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (radioConn) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

// Only opaque lock IDs and boolean status travel with headset inventories.
// The receiving computer's approval and audio never leave it.
type lockSignal struct {
	Available bool   `json:"available,omitempty"`
	ID        string `json:"id"`
	Request   bool   `json:"request,omitempty"`
	Active    bool   `json:"active,omitempty"`
}

type syncFrame struct {
	Locks   map[string]lockSignal   `json:"locks,omitempty"`
	Devices map[string]*sharedState `json:"devices,omitempty"`
	// Clients request a turn with a fresh token. The host echoes it only
	// to the selected client. Older peers omit Coordinated.
	Coordinated bool              `json:"coordinated,omitempty"`
	Turns       map[string]string `json:"turns,omitempty"`
	// Broadcast groups. Clients report themselves. The host answers with
	// every member and always includes its plan, even an empty one.
	Member  *groupMember   `json:"member,omitempty"`
	Members []groupMember  `json:"members,omitempty"`
	Plan    *broadcastPlan `json:"plan,omitempty"`
	// Peers that accept audio frames list the groups they want over
	// Bluetooth. The host lists what it and its other clients want.
	Audio    int      `json:"audio,omitempty"`
	Listen   []string `json:"listen,omitempty"`
	Protocol int      `json:"protocol,omitempty"`
	// An empty inventory must invalidate all previously received state.
	Inventory bool     `json:"inventory,omitempty"`
	Command   *cmdArgs `json:"command,omitempty"`
	ID        uint64   `json:"id,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Only acknowledged, live operations. No queue of commands survives a disconnect.
type syncPeer struct {
	group   *syncGroup
	ctx     context.Context
	cancel  context.CancelFunc
	out     chan syncFrame
	audio   chan []byte // dropped when full, unlike sync frames
	serial  sync.Mutex
	next    uint64
	replies chan syncFrame
	busy    chan struct{}
	// Protected by group.mu. Received maps are immutable after publication.
	locks       map[string]lockSignal
	refreshed   time.Time
	devices     map[string]*sharedState
	turns       map[string]string
	coordinated bool
	received    bool
	member      *groupMember
	members     []groupMember
	plan        *broadcastPlan
	hears       bool // accepts audio frames
	listen      []string
	protocol    int
	waiting     uint64 // the unanswered request, which may have timed out
}

// Caller holds group.mu.
func (p *syncPeer) name() string {
	switch {
	case p.member != nil && p.member.Name != "":
		return p.member.Name
	case len(p.members) > 0 && p.members[0].Name != "": // the host lists itself first
		return p.members[0].Name
	case p.group.host:
		return "a group member"
	}
	return "the group host"
}

func (p *syncPeer) sendAudio(frame []byte) {
	select {
	case p.audio <- frame:
	default:
	}
}

func (p *syncPeer) request(a cmdArgs) error {
	p.serial.Lock()
	defer p.serial.Unlock()
	if p.ctx.Err() != nil {
		return errSyncLost
	}
	s := p.group
	s.mu.Lock()
	if p.waiting != 0 {
		// Older peers drop the link on overlapping commands.
		s.mu.Unlock()
		return errSyncBusy
	}
	select {
	case <-p.replies: // the late answer to a request that timed out
	default:
	}
	p.next++
	p.waiting = p.next
	s.mu.Unlock()
	if !p.send(syncFrame{ID: p.next, Command: &a}) {
		return errSyncLost
	}
	select {
	case reply := <-p.replies:
		if reply.Error == errSyncUnavailable.Error() {
			s.mu.Lock()
			older, name := p.protocol < syncProtocol, p.name()
			s.mu.Unlock()
			if older {
				return fmt.Errorf("Update AudioMux on %s to use this in the group", name)
			}
		}
		if reply.Error != "" {
			return errors.New(reply.Error)
		}
		return nil
	case <-p.ctx.Done():
		return errSyncLost
	case <-time.After(syncRequestTimeout):
		return errSyncTimeout
	}
}

func (p *syncPeer) send(f syncFrame) bool {
	select {
	case <-p.ctx.Done():
		return false
	case p.out <- f:
		return true
	default:
		p.cancel()
		return false
	}
}

func (p *syncPeer) receive(f syncFrame) bool {
	switch {
	case f.Command != nil:
		if f.ID == 0 {
			return false
		}
		select {
		case p.busy <- struct{}{}:
		default:
			return false
		}
		go func() {
			reply := syncFrame{ID: f.ID}
			if err := p.group.execute(p, *f.Command); err != nil {
				reply.Error = err.Error()
			}
			<-p.busy
			p.send(reply)
		}()
	case f.ID != 0:
		s := p.group
		s.mu.Lock()
		defer s.mu.Unlock()
		if f.ID != p.waiting {
			return false
		}
		p.waiting = 0
		select {
		case p.replies <- f: // request drained the buffer before sending
		default:
		}
	case f.Inventory:
		if !validInventory(f.Devices) || len(f.Turns) > 64 || len(f.Locks) > 64 || f.Protocol < 0 {
			return false
		}
		for id, signal := range f.Locks {
			if _, ok := f.Devices[id]; !ok || signal.ID == "" || len(signal.ID) > 64 {
				return false
			}
		}
		for id, token := range f.Turns {
			if len(id) != 32 || token == "" || len(token) > 64 {
				return false
			}
		}
		s := p.group
		// Each side accepts only what its role expects.
		if s.host && (f.Members != nil || f.Plan != nil) || !s.host && f.Member != nil ||
			f.Member != nil && !f.Member.valid() || len(f.Members) > maxMembers || f.Plan != nil && f.Plan.validate() != nil ||
			len(f.Listen) > maxGroups || slices.ContainsFunc(f.Listen, func(id string) bool { return !validID(id) }) {
			return false
		}
		for i := range f.Members {
			if !f.Members[i].valid() {
				return false
			}
		}
		s.mu.Lock()
		p.devices = f.Devices
		p.locks, p.refreshed = f.Locks, time.Now()
		p.turns, p.coordinated, p.received = f.Turns, f.Coordinated, true
		p.member, p.members, p.plan = f.Member, f.Members, f.Plan
		p.hears, p.listen, p.protocol = f.Audio > 0, f.Listen, f.Protocol
		s.mu.Unlock()
	}
	return true
}

// readSyncFrame returns either a JSON frame or a raw audio frame.
func readSyncFrame(r io.Reader) (f syncFrame, audio []byte, err error) {
	var size [4]byte
	if _, err = io.ReadFull(r, size[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(size[:])
	isAudio := n&audioFrameFlag != 0
	n &^= audioFrameFlag
	if n == 0 || n > maxSyncFrame || isAudio && n > maxAudioPacket+128 {
		return f, nil, errors.New("invalid sync frame size")
	}
	data := make([]byte, n)
	if _, err = io.ReadFull(r, data); err == nil && isAudio {
		audio = data
	} else if err == nil {
		err = json.Unmarshal(data, &f)
	}
	return
}

func (p *syncPeer) writeLoop(w io.Writer) {
	defer p.cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var previous []byte
	var sent time.Time
	for {
		var f syncFrame
		select {
		case <-p.ctx.Done():
			return
		case frame := <-p.audio:
			if _, err := w.Write(frame); err != nil {
				return
			}
			continue
		case f = <-p.out:
		case <-tick.C: // heartbeat
		}
		data, err := json.Marshal(f)
		if err != nil || len(data) > maxSyncFrame {
			return
		}
		if f.Inventory {
			// Renew live locks separately from transport heartbeats. A stalled
			// inventory loop must not keep a microphone open.
			if bytes.Equal(data, previous) && (len(f.Locks) == 0 || time.Since(sent) < time.Second) {
				continue
			}
			previous, sent = data, time.Now()
		}
		if _, err = w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(data))), data...)); err != nil {
			return
		}
	}
}

// Generate two distinct TLS identities from the group key.
// Each side trusts exactly the opposite certificate, never the OS root pool.
func peerTLS(secret []byte, hosting bool) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "audiomux.local"}
	trust := x509.NewCertPool()
	for _, role := range []string{"mac", "controller"} {
		seed := sha256.Sum256(append([]byte("audiomux-pair-v1/"+role), secret...))
		key := ed25519.NewKeyFromSeed(seed[:])
		// Fixed certificate fields make the two independently generated DER
		// values identical. Retain the original role labels for wire compatibility.
		template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{cfg.ServerName},
			NotBefore: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
			KeyUsage: x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
		if err != nil {
			return nil, err
		}
		if (role == "mac") == hosting {
			cfg.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
		} else {
			cert, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, err
			}
			trust.AddCert(cert)
		}
	}
	if hosting {
		cfg.ClientCAs = trust
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	} else {
		cfg.RootCAs = trust
	}
	return cfg, nil
}

var (
	errSyncAuth   = errors.New("Bluetooth authentication failed. Check the group code")
	errSyncSilent = errors.New("The other computer accepted the Bluetooth connection but didn't answer. Restart AudioMux on it if this continues")
)

// Only a certificate check reveals a different group code. Timeouts and dropped links don't.
// crypto/tls reports the peer's alert as a "remote error" with an unexported alert type.
func rejected(err error) bool {
	var verify *tls.CertificateVerificationError
	var op *net.OpError
	return errors.As(err, &verify) || errors.As(err, &op) && op.Op == "remote error" &&
		slices.Contains([]string{"tls: bad certificate", "tls: unknown certificate authority", "tls: certificate required"}, op.Err.Error())
}

func handshakeFailed(err error) bool {
	return errors.Is(err, errSyncAuth) || errors.Is(err, errSyncSilent)
}

func (s *syncGroup) handshake(ctx context.Context, raw io.ReadWriteCloser, hosting bool) (*tls.Conn, error) {
	key := sha256.Sum256([]byte("audiomux-bluetooth-sync-v1/" + s.code))
	cfg, err := peerTLS(key[:], hosting)
	if err != nil {
		return nil, err
	}
	cfg.NextProtos = []string{"audiomux-sync/1"}
	conn := tls.Client(radioConn{raw}, cfg)
	if hosting {
		conn = tls.Server(radioConn{raw}, cfg)
	}
	if err = conn.HandshakeContext(ctx); err != nil {
		if rejected(err) {
			return nil, errSyncAuth
		}
		return nil, errSyncSilent
	}
	return conn, nil
}

func (s *syncGroup) serve(raw io.ReadWriteCloser) error {
	if s.ctx.Err() != nil {
		raw.Close()
		return errSyncLost
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer func() {
		if stop() {
			raw.Close()
		}
	}()
	timer := time.AfterFunc(syncTimeout, cancel)
	defer timer.Stop()
	conn, err := s.handshake(ctx, raw, s.host)
	if err != nil {
		return err
	}
	p := &syncPeer{group: s, ctx: ctx, cancel: cancel, out: make(chan syncFrame, 12), audio: make(chan []byte, 32),
		replies: make(chan syncFrame, 1), busy: make(chan struct{}, 1)}
	s.mu.Lock()
	s.peers = append(s.peers, p)
	s.problem = ""
	s.mu.Unlock()
	defer s.remove(p)
	go p.writeLoop(conn)
	for {
		timer.Reset(syncTimeout)
		f, audio, err := readSyncFrame(conn)
		if err != nil || ctx.Err() != nil {
			return errSyncLost
		}
		if audio != nil {
			s.relayAudio(p, audio)
		} else if !p.receive(f) {
			return errSyncLost
		}
	}
}

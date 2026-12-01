package session

import (
	"crypto/rand"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"ic7300-lan-bridge/internal/protocol"
)

type Config struct {
	Name                  string
	LocalSID              [4]byte
	EnableIdle            bool
	DelayIdleUntilTracked bool // true on 50001 so Login reply is guaranteed to be seq=1
	IdleFastInterval      time.Duration
	IdleSlowInterval      time.Duration
	IdleBackoffAfter      time.Duration
	PingInterval          time.Duration
	RetransmitInterval    time.Duration
	StaleTimeout          time.Duration
	RxHoldWindow          time.Duration
	DisableRxOrdering     bool // optional bypass for raw diagnostic tests
}

func DefaultConfig(name string, localSID [4]byte) Config {
	return Config{
		Name:               name,
		LocalSID:           localSID,
		EnableIdle:         true,
		IdleFastInterval:   100 * time.Millisecond,
		IdleSlowInterval:   1 * time.Second,
		IdleBackoffAfter:   1 * time.Second,
		PingInterval:       500 * time.Millisecond,
		RetransmitInterval: 100 * time.Millisecond,
		StaleTimeout:       15 * time.Second,
		RxHoldWindow:       100 * time.Millisecond,
	}
}

type Callbacks struct {
	Send         func(pkt []byte) error
	OnReady      func()
	OnPayload    func(pkt []byte)
	OnDisconnect func(reason string)
}

// PeerSession manages the common 16B Icom UDP transport state for one client stream.
type PeerSession struct {
	cfg       Config
	cb        Callbacks
	remote    *net.UDPAddr
	startTime time.Time

	mu              sync.Mutex
	remoteSID       [4]byte
	txSeq           uint16
	pingSeq         uint16
	lastHeard       time.Time
	lastTrackedSent time.Time
	idleStarted     bool
	pingStarted     bool
	closed          bool

	txRing  *TxRing
	rxOrder *RxOrder

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	// Stats
	PacketsSent     atomic.Uint64
	PacketsRecv     atomic.Uint64
	RetransmitsSent atomic.Uint64
	RetransmitReqs  atomic.Uint64
}

func NewPeerSession(remote *net.UDPAddr, cfg Config, cb Callbacks) *PeerSession {
	var randPing [2]byte
	_, _ = rand.Read(randPing[:])

	now := time.Now()
	s := &PeerSession{
		cfg:             cfg,
		cb:              cb,
		remote:          remote,
		startTime:       now,
		txSeq:           1,
		pingSeq:         binary.LittleEndian.Uint16(randPing[:]),
		lastHeard:       now,
		lastTrackedSent: now,
		txRing:          NewTxRing(DefaultTxRingSize),
		rxOrder:         NewRxOrder(cfg.RxHoldWindow),
		stopCh:          make(chan struct{}),
	}

	s.wg.Add(1)
	go s.maintenanceLoop()
	return s
}

func (s *PeerSession) RemoteAddr() *net.UDPAddr { return s.remote }

func (s *PeerSession) LocalSID() [4]byte { return s.cfg.LocalSID }

func (s *PeerSession) RemoteSID() [4]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remoteSID
}

func (s *PeerSession) LastHeard() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastHeard
}

func (s *PeerSession) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// StartIdle explicitly enables periodic 16B idle packets (used on 50001 after Login reply seq=1).
func (s *PeerSession) StartIdle() {
	s.mu.Lock()
	s.idleStarted = s.cfg.EnableIdle
	s.pingStarted = true
	s.mu.Unlock()
}

// SendTracked stamps header seq/SIDs, caches the packet in TxRing, and transmits it.
func (s *PeerSession) SendTracked(pkt []byte) error {
	if len(pkt) < protocol.ControlSize {
		return protocol.ErrShortPacket
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	seq := s.txSeq
	s.txSeq = nextSeq(s.txSeq)
	remoteSID := s.remoteSID
	isIdle := len(pkt) == protocol.ControlSize && binary.LittleEndian.Uint16(pkt[4:6]) == protocol.TypeDataIdle
	if !isIdle {
		s.lastTrackedSent = time.Now()
		if s.cfg.EnableIdle && s.cfg.DelayIdleUntilTracked && !s.idleStarted {
			s.idleStarted = true
		}
	}
	s.mu.Unlock()

	wire := make([]byte, len(pkt))
	copy(wire, pkt)
	binary.LittleEndian.PutUint16(wire[6:8], seq)
	copy(wire[8:12], s.cfg.LocalSID[:])
	copy(wire[12:16], remoteSID[:])

	s.txRing.Put(seq, wire)
	s.PacketsSent.Add(1)
	if s.cb.Send != nil {
		return s.cb.Send(wire)
	}
	return nil
}

// SendUntracked transmits a raw packet (control / ping / disconnect) without advancing txSeq.
func (s *PeerSession) SendUntracked(pkt []byte) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil
	}
	s.PacketsSent.Add(1)
	if s.cb.Send != nil {
		return s.cb.Send(pkt)
	}
	return nil
}

// HandleDatagram processes one incoming UDP datagram from this peer.
func (s *PeerSession) HandleDatagram(raw []byte) {
	if len(raw) < protocol.ControlSize {
		return
	}
	now := time.Now()
	s.PacketsRecv.Add(1)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.lastHeard = now
	s.mu.Unlock()

	// Ping packet (21B, first byte may be 0x15 or 0x00).
	if protocol.IsPingPacket(raw) {
		s.handlePing(raw)
		return
	}

	h, err := protocol.ParseHeader(raw)
	if err != nil {
		return
	}

	// Handshake & disconnect control packets (16B).
	if len(raw) == protocol.ControlSize {
		switch h.Type {
		case protocol.TypeAreYouThere:
			s.mu.Lock()
			s.remoteSID = h.SentID
			s.mu.Unlock()
			reply := protocol.EncodeControlPacket(protocol.TypeIAmHere, h.Seq, s.cfg.LocalSID, h.SentID)
			_ = s.SendUntracked(reply)
			return

		case protocol.TypeReady:
			s.mu.Lock()
			s.remoteSID = h.SentID
			s.pingStarted = true
			if s.cfg.EnableIdle && !s.cfg.DelayIdleUntilTracked {
				s.idleStarted = true
			}
			s.mu.Unlock()
			reply := protocol.EncodeControlPacket(protocol.TypeReady, h.Seq, s.cfg.LocalSID, h.SentID)
			_ = s.SendUntracked(reply)
			if s.cb.OnReady != nil {
				s.cb.OnReady()
			}
			return

		case protocol.TypeDisconnect:
			ack := protocol.EncodeControlPacket(protocol.TypeDataIdle, h.Seq, s.cfg.LocalSID, h.SentID)
			_ = s.SendUntracked(ack)
			s.Close("peer disconnect")
			return
		}
	}

	// Retransmit request (16B single or >=20B range/multi).
	if h.Type == protocol.TypeRetransmit {
		s.handleRetransmitRequest(raw)
		return
	}

	// Tracked data or idle packet (type == 0x0000).
	if h.Type == protocol.TypeDataIdle {
		if h.Seq == 0 || s.cfg.DisableRxOrdering {
			if len(raw) > protocol.ControlSize && s.cb.OnPayload != nil {
				s.cb.OnPayload(raw)
			}
			return
		}
		ready := s.rxOrder.Push(h.Seq, raw, now)
		for _, pkt := range ready {
			if len(pkt) > protocol.ControlSize && s.cb.OnPayload != nil {
				s.cb.OnPayload(pkt)
			}
		}
	}
}

func (s *PeerSession) handlePing(raw []byte) {
	ping, err := protocol.ParsePingPacket(raw)
	if err != nil {
		return
	}
	if ping.Reply == 0x00 {
		// Request from client: swap SIDs, set Reply=0x01, echo seq & counter.
		s.mu.Lock()
		if s.remoteSID == ([4]byte{}) {
			s.remoteSID = ping.Header.SentID
		}
		remoteSID := s.remoteSID
		s.mu.Unlock()

		resp := protocol.PingPacket{
			Header: protocol.Header{
				Len:    protocol.PingSize,
				Type:   protocol.TypePing,
				Seq:    ping.Header.Seq,
				SentID: s.cfg.LocalSID,
				RcvdID: remoteSID,
			},
			Reply:   0x01,
			Counter: ping.Counter,
		}
		_ = s.SendUntracked(resp.Encode())
		return
	}

	// Reply to our ping.
	s.mu.Lock()
	if ping.Header.Seq == s.pingSeq {
		s.pingSeq++
	}
	s.mu.Unlock()
}

func (s *PeerSession) handleRetransmitRequest(raw []byte) {
	ranges, err := protocol.ParseRetransmitRanges(raw)
	if err != nil {
		return
	}
	remoteSID := s.RemoteSID()

	const maxExpandedPerRequest = 64
	sentCount := 0
	for _, r := range ranges {
		cur := r.Start
		for {
			if sentCount >= maxExpandedPerRequest {
				return
			}
			cached := s.txRing.Get(cur)
			if cached != nil {
				// Send twice for loss resilience (matches kappanhang & Icom radio behavior).
				_ = s.SendUntracked(cached)
				_ = s.SendUntracked(cached)
				s.RetransmitsSent.Add(1)
			} else {
				// Not in buffer: send untracked idle carrying requested seq so peer does not stall.
				idle := protocol.EncodeControlPacket(protocol.TypeDataIdle, cur, s.cfg.LocalSID, remoteSID)
				_ = s.SendUntracked(idle)
			}
			sentCount++
			if cur == r.End {
				break
			}
			cur = nextSeq(cur)
		}
	}
}

func (s *PeerSession) sendPing() {
	s.mu.Lock()
	if !s.pingStarted || s.closed || s.remoteSID == ([4]byte{}) {
		s.mu.Unlock()
		return
	}
	seq := s.pingSeq
	remoteSID := s.remoteSID
	s.mu.Unlock()

	var counter [4]byte
	binary.LittleEndian.PutUint32(counter[:], uint32(time.Since(s.startTime).Milliseconds()))
	pkt := protocol.PingPacket{
		Header: protocol.Header{
			Len:    protocol.PingSize,
			Type:   protocol.TypePing,
			Seq:    seq,
			SentID: s.cfg.LocalSID,
			RcvdID: remoteSID,
		},
		Reply:   0x00,
		Counter: counter,
	}
	_ = s.SendUntracked(pkt.Encode())
}

func (s *PeerSession) sendIdleIfDue(now time.Time, lastIdle *time.Time) {
	s.mu.Lock()
	enabled := s.idleStarted && !s.closed && s.remoteSID != ([4]byte{})
	lastTracked := s.lastTrackedSent
	s.mu.Unlock()
	if !enabled {
		return
	}

	interval := s.cfg.IdleFastInterval
	if now.Sub(lastTracked) >= s.cfg.IdleBackoffAfter {
		interval = s.cfg.IdleSlowInterval
	}
	if now.Sub(*lastIdle) < interval {
		return
	}
	*lastIdle = now

	idle := protocol.EncodeControlPacket(protocol.TypeDataIdle, 0, s.cfg.LocalSID, s.RemoteSID())
	_ = s.SendTracked(idle)
}

func (s *PeerSession) pollRetransmits(now time.Time) {
	if s.cfg.DisableRxOrdering {
		return
	}
	ranges, ready := s.rxOrder.PollRetransmits(now)
	for _, pkt := range ready {
		if len(pkt) > protocol.ControlSize && s.cb.OnPayload != nil {
			s.cb.OnPayload(pkt)
		}
	}
	if len(ranges) == 0 {
		return
	}
	remoteSID := s.RemoteSID()
	if remoteSID == ([4]byte{}) {
		return
	}
	s.RetransmitReqs.Add(uint64(len(ranges)))
	if len(ranges) == 1 && ranges[0].Start == ranges[0].End {
		req := protocol.EncodeRetransmitSingle(ranges[0].Start, s.cfg.LocalSID, remoteSID)
		_ = s.SendUntracked(req)
		return
	}
	req := protocol.EncodeRetransmitRanges(ranges, s.cfg.LocalSID, remoteSID)
	_ = s.SendUntracked(req)
}

func (s *PeerSession) maintenanceLoop() {
	defer s.wg.Done()

	tickInterval := 50 * time.Millisecond
	if s.cfg.RetransmitInterval > 0 && s.cfg.RetransmitInterval < tickInterval {
		tickInterval = s.cfg.RetransmitInterval
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	lastPing := time.Time{}
	lastIdle := time.Time{}
	lastRetx := time.Time{}

	for {
		select {
		case <-s.stopCh:
			return
		case now := <-ticker.C:
			if s.cfg.StaleTimeout > 0 && now.Sub(s.LastHeard()) > s.cfg.StaleTimeout {
				s.Close("stale timeout")
				return
			}
			if s.cfg.PingInterval > 0 && now.Sub(lastPing) >= s.cfg.PingInterval {
				lastPing = now
				s.sendPing()
			}
			if s.cfg.EnableIdle {
				s.sendIdleIfDue(now, &lastIdle)
			}
			if s.cfg.RetransmitInterval > 0 && now.Sub(lastRetx) >= s.cfg.RetransmitInterval {
				lastRetx = now
				s.pollRetransmits(now)
			}
		}
	}
}

func (s *PeerSession) Close(reason string) {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.stopCh)
		if s.cb.OnDisconnect != nil {
			s.cb.OnDisconnect(reason)
		}
	})
}

func (s *PeerSession) Wait() {
	s.wg.Wait()
}

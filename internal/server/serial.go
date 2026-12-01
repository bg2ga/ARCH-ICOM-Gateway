package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"ic7300-lan-bridge/internal/civ"
	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/protocol"
	"ic7300-lan-bridge/internal/session"
)

const (
	maxSerialClients      = 16
	maxSerialClientsPerIP = 1
	pttWatchdogTimeout    = 180 * time.Second
)

type serialClient struct {
	peer       *session.PeerSession
	streamOpen bool
	civSendSeq uint16
}

type serialServer struct {
	cfg            *config.Config
	logger         *slog.Logger
	conn           *net.UDPConn
	localSID       [4]byte
	serial         hal.SerialPort
	shim           civ.Shim
	authCheck      func(ip net.IP) (StreamParams, bool)
	sessionTimings func(*session.Config)

	mu      sync.Mutex
	clients map[string]*serialClient

	// Serialized CI-V write queue: prevents back-to-back client bursts (e.g. 8 meter polls in 1ms)
	// from overflowing the IC-7300 UART while 0x27 waterfall data is streaming.
	txQueue     chan []byte
	safetyQueue chan []byte
	rxReplySig  chan struct{}
	writeMu     sync.Mutex

	pttMu      sync.Mutex
	pttActive  bool
	pttTimer   *time.Timer
	pttTimeout time.Duration

	// Spectrum & CI-V throughput diagnostics (logged every 5s when active).
	scopeInFrags   atomic.Uint64
	scopeRawSweeps atomic.Uint64
	scopeOutSweeps atomic.Uint64
	civSentRadio   atomic.Uint64
	civLocalReply  atomic.Uint64
	lastRawFPS     atomic.Uint32 // fixed-point x10
	lastOutFPS     atomic.Uint32 // fixed-point x10
	lastStatsTime  time.Time

	// Passive radio power & frequency tracker (updated from real radio replies + idle 0x03 probe).
	lastRadioRxNano atomic.Int64
	lastFreqHz      atomic.Uint64

	interp       *civ.ScopeInterpolator
	interpCancel context.CancelFunc

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func newSerialServer(
	cfg *config.Config,
	logger *slog.Logger,
	conn *net.UDPConn,
	localIP net.IP,
	serial hal.SerialPort,
	shim civ.Shim,
	authCheck func(net.IP) (StreamParams, bool),
	timings func(*session.Config),
) *serialServer {
	lport := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	s := &serialServer{
		cfg:            cfg,
		logger:         logger.With("port", "serial"),
		conn:           conn,
		localSID:       protocol.MakeSID(localIP, lport),
		serial:         serial,
		shim:           shim,
		authCheck:      authCheck,
		sessionTimings: timings,
		clients:        make(map[string]*serialClient),
		txQueue:        make(chan []byte, 128),
		safetyQueue:    make(chan []byte, 32),
		rxReplySig:     make(chan struct{}, 1),
		pttTimeout:     pttWatchdogTimeout,
		stopCh:         make(chan struct{}),
	}
	if cfg.Radio.SpectrumMode == config.SpectrumReassemble && cfg.Radio.SpectrumInterpFPS > 0 {
		s.interp = civ.NewScopeInterpolator(cfg.Radio.SpectrumInterpFPS, s.broadcastScopeFrame)
	}
	return s
}

func (s *serialServer) broadcastScopeFrame(frame []byte) {
	s.mu.Lock()
	targets := make([]*serialClient, 0, len(s.clients))
	for _, c := range s.clients {
		if c.streamOpen {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	s.scopeOutSweeps.Add(1)
	for _, c := range targets {
		s.sendCIVToClient(c, frame)
	}
}

func decodeCIVBCDFreq(bcd []byte) (uint64, bool) {
	if len(bcd) != 5 {
		return 0, false
	}
	var hz uint64
	var mult uint64 = 1
	for _, b := range bcd {
		lo := uint64(b & 0x0F)
		hi := uint64(b >> 4)
		if lo > 9 || hi > 9 {
			return 0, false
		}
		hz += lo * mult
		mult *= 10
		hz += hi * mult
		mult *= 10
	}
	return hz, true
}

func (s *serialServer) radioStatus() (poweredOn bool, freqHz uint64) {
	last := s.lastRadioRxNano.Load()
	if last > 0 && time.Since(time.Unix(0, last)) < 5*time.Second {
		return true, s.lastFreqHz.Load()
	}
	return false, 0
}

func (s *serialServer) start(ctx context.Context) {
	s.wg.Add(4)
	go func() {
		defer s.wg.Done()
		s.udpReadLoop()
	}()
	go func() {
		defer s.wg.Done()
		s.serialWriteLoop(ctx)
	}()
	go func() {
		defer s.wg.Done()
		s.serialReadLoop(ctx)
	}()
	go func() {
		defer s.wg.Done()
		s.idleRadioProbeLoop(ctx)
	}()
	if s.interp != nil {
		ictx, icancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.interpCancel = icancel
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.interp.Run(ictx)
		}()
	}
}

func (s *serialServer) stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.mu.Lock()
	icancel := s.interpCancel
	s.mu.Unlock()
	if icancel != nil {
		icancel()
	}
	// Safety dead-man switch: ensure radio returns to RX if server stops while TX was enabled.
	s.forcePTTOff("serial server stopping")
	_ = s.serial.Close()

	s.mu.Lock()
	list := make([]*serialClient, 0, len(s.clients))
	for _, c := range s.clients {
		list = append(list, c)
	}
	s.clients = make(map[string]*serialClient)
	s.mu.Unlock()

	for _, c := range list {
		c.peer.Close("server shutdown")
		c.peer.Wait()
	}
	s.wg.Wait()
}

func (s *serialServer) disconnectByIP(ip net.IP) {
	s.mu.Lock()
	var targets []*serialClient
	for k, c := range s.clients {
		if c.peer.RemoteAddr().IP.Equal(ip) {
			delete(s.clients, k)
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	for _, c := range targets {
		c.peer.Close("control disconnected")
		c.peer.Wait()
	}
	// Safety dead-man switch: if a transmitting client drops abruptly, force PTT OFF.
	if len(targets) > 0 {
		s.forcePTTOff("client disconnected")
	}
}

func (s *serialServer) udpReadLoop() {
	buf := make([]byte, 2048)
	for {
		n, remote, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if remote == nil || remote.Port == 0 || remote.Port == 65535 {
			continue
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])

		c := s.getOrCreateClient(remote)
		if c == nil {
			continue
		}
		c.peer.HandleDatagram(pkt)
	}
}

func (s *serialServer) getOrCreateClient(remote *net.UDPAddr) *serialClient {
	key := remote.String()
	s.mu.Lock()
	if c, ok := s.clients[key]; ok {
		s.mu.Unlock()
		return c
	}
	if len(s.clients) >= maxSerialClients {
		s.mu.Unlock()
		s.logger.Warn("serial client limit reached", "remote", key)
		return nil
	}
	perIP := 0
	for _, existing := range s.clients {
		if existing.peer.RemoteAddr().IP.Equal(remote.IP) {
			perIP++
		}
	}
	if perIP >= maxSerialClientsPerIP {
		s.mu.Unlock()
		s.logger.Warn("serial client per-IP limit reached", "remote", key)
		return nil
	}
	s.mu.Unlock()

	if s.authCheck != nil {
		if _, ok := s.authCheck(remote.IP); !ok {
			return nil
		}
	}

	c := &serialClient{}
	scfg := session.DefaultConfig("serial", s.localSID)
	if s.sessionTimings != nil {
		s.sessionTimings(&scfg)
	}
	c.peer = session.NewPeerSession(remote, scfg, session.Callbacks{
		Send: func(pkt []byte) error {
			_, err := s.conn.WriteToUDP(pkt, remote)
			return err
		},
		OnPayload: func(pkt []byte) {
			s.handlePayload(c, pkt)
		},
		OnDisconnect: func(reason string) {
			s.mu.Lock()
			if cur, ok := s.clients[key]; ok && cur == c {
				delete(s.clients, key)
			}
			empty := len(s.clients) == 0
			s.mu.Unlock()
			if empty {
				s.forcePTTOff("last serial client disconnected")
			}
			s.logger.Info("serial client disconnected", "remote", key, "reason", reason)
		},
	})

	s.mu.Lock()
	s.clients[key] = c
	s.mu.Unlock()
	s.logger.Info("new serial client", "remote", key)
	return c
}

func (s *serialServer) handlePayload(c *serialClient, pkt []byte) {
	if len(pkt) == protocol.OpenCloseSize && pkt[0x10] == protocol.SerialMarkerOpenClose {
		oc, err := protocol.ParseOpenClosePacket(pkt)
		if err != nil {
			return
		}
		s.mu.Lock()
		c.streamOpen = oc.IsOpen()
		s.mu.Unlock()
		s.logger.Debug("serial open/close", "open", oc.IsOpen(), "magic", oc.Magic)
		return
	}

	if len(pkt) > protocol.CivHeaderSize && pkt[0x10] == protocol.SerialMarkerCIVData {
		civPkt, err := protocol.ParseCivDataPacket(pkt)
		if err != nil {
			s.logger.Warn("bad civ packet", "err", err)
			return
		}
		s.mu.Lock()
		c.streamOpen = true
		s.mu.Unlock()

		out, localReply, blocked := s.shim.ClientToRadio(civPkt.Data)
		if blocked {
			if len(localReply) > 0 {
				if localReply[4] == 0xFA {
					s.logger.Warn("blocked client CI-V frame", "frame", fmt.Sprintf("%X", civPkt.Data))
				} else {
					s.civLocalReply.Add(1)
				}
				s.sendCIVToClient(c, localReply)
			}
			return
		}
		if len(out) > 0 {
			s.civSentRadio.Add(1)
			s.logger.Debug("CIV C->R", "in", fmt.Sprintf("%X", civPkt.Data), "out", fmt.Sprintf("%X", out))
			if civ.IsSafetyCriticalFrame(civPkt.Data) {
				select {
				case s.safetyQueue <- out:
				case <-s.stopCh:
				}
			} else {
				select {
				case s.txQueue <- out:
				default:
					s.logger.Warn("serial TX queue full, rejecting CI-V frame")
					if nak := civ.NAKForFrame(civPkt.Data); len(nak) > 0 {
						s.sendCIVToClient(c, nak)
					}
				}
			}
		}
	}
}

func (s *serialServer) serialWriteLoop(ctx context.Context) {
	// Pace consecutive CI-V commands on real hardware so IC-7300 does not drop burst meter polls.
	maxWait := 12 * time.Millisecond
	if s.cfg.Serial.Driver == "mock" {
		maxWait = 2 * time.Millisecond
	}

	nextFrame := func() ([]byte, bool) {
		select {
		case frame := <-s.safetyQueue:
			return frame, true
		default:
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-s.stopCh:
			return nil, false
		case frame := <-s.safetyQueue:
			return frame, true
		case frame := <-s.txQueue:
			return frame, true
		}
	}

	for {
		frame, ok := nextFrame()
		if !ok {
			return
		}
		if err := s.writeAndWait(ctx, frame, maxWait); err != nil {
			s.logger.Warn("serial write failed", "err", err)
			continue
		}
	}
}

// writeImmediate serializes a safety command with the normal writer. It waits for
// the write mutex instead of dropping the frame when queues are congested.
func (s *serialServer) writeImmediate(frame []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.serial.IsOnline() {
		return fmt.Errorf("serial port offline")
	}
	select {
	case <-s.rxReplySig:
	default:
	}
	n, err := s.serial.Write(frame)
	if err != nil {
		if civ.IsSafetyCriticalFrame(frame) {
			s.shim.MarkPTTOff()
		}
		return err
	}
	if n != len(frame) {
		if civ.IsSafetyCriticalFrame(frame) {
			s.shim.MarkPTTOff()
		}
		return fmt.Errorf("short serial write: %d/%d", n, len(frame))
	}
	s.observeWrittenFrame(frame)
	return nil
}

func (s *serialServer) writeAndWait(ctx context.Context, frame []byte, maxWait time.Duration) error {
	s.writeMu.Lock()
	select {
	case <-s.rxReplySig:
	default:
	}
	n, err := s.serial.Write(frame)
	s.writeMu.Unlock()
	if err != nil {
		if civ.IsSafetyCriticalFrame(frame) {
			s.shim.MarkPTTOff()
		}
		return err
	}
	if n != len(frame) {
		if civ.IsSafetyCriticalFrame(frame) {
			s.shim.MarkPTTOff()
		}
		return fmt.Errorf("short serial write: %d/%d", n, len(frame))
	}
	s.observeWrittenFrame(frame)
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopCh:
		return context.Canceled
	case <-s.rxReplySig:
		return nil
	case <-timer.C:
		return nil
	}
}

func (s *serialServer) observeWrittenFrame(frame []byte) {
	if len(frame) < 8 || frame[4] != 0x1C || frame[5] != 0x00 {
		return
	}
	on := frame[6] != 0x00
	s.pttMu.Lock()
	defer s.pttMu.Unlock()
	if s.pttTimer != nil {
		s.pttTimer.Stop()
		s.pttTimer = nil
	}
	s.pttActive = on
	if on {
		s.pttTimer = time.AfterFunc(s.pttTimeout, func() {
			s.forcePTTOff("software PTT watchdog")
		})
	}
}

func (s *serialServer) forcePTTOff(reason string) {
	if s.cfg == nil || !s.cfg.Radio.TXEnabled {
		return
	}
	s.pttMu.Lock()
	active := s.pttActive
	if s.pttTimer != nil {
		s.pttTimer.Stop()
		s.pttTimer = nil
	}
	s.pttActive = false
	s.pttMu.Unlock()
	if !active && s.shim != nil && !s.shim.IsInTX() {
		return
	}
	if s.shim != nil {
		s.shim.MarkPTTOff()
	}
	if !s.serial.IsOnline() {
		return
	}
	s.logger.Warn("forcing radio PTT OFF", "reason", reason)
	off := []byte{0xFE, 0xFE, s.cfg.RealCIVByte(), 0xE0, 0x1C, 0x00, 0x00, 0xFD}
	if err := s.writeImmediate(off); err != nil {
		s.logger.Error("failed to force PTT OFF", "reason", reason, "err", err)
	}
}

func (s *serialServer) sendCIVToClient(c *serialClient, frame []byte) {
	s.mu.Lock()
	if !c.streamOpen {
		s.mu.Unlock()
		return
	}
	seq := c.civSendSeq
	c.civSendSeq++
	s.mu.Unlock()

	pkt := protocol.CivDataPacket{
		CivSeq: seq,
		Data:   frame,
	}
	_ = c.peer.SendTracked(pkt.Encode())
}

func (s *serialServer) idleRadioProbeLoop(ctx context.Context) {
	// Only probe when no 50002 client is streaming so we never add extra bus traffic during operation.
	probeFrame := []byte{0xFE, 0xFE, s.cfg.RealCIVByte(), 0xE0, 0x03, 0xFD}
	probeOnce := func() {
		if !s.serial.IsOnline() {
			return
		}
		s.mu.Lock()
		hasOpenClient := false
		for _, c := range s.clients {
			if c.streamOpen {
				hasOpenClient = true
				break
			}
		}
		s.mu.Unlock()
		if hasOpenClient {
			return
		}
		select {
		case s.txQueue <- probeFrame:
		default:
		}
	}

	// Quick initial probe right after startup so UI knows radio power state immediately.
	select {
	case <-ctx.Done():
		return
	case <-s.stopCh:
		return
	case <-time.After(250 * time.Millisecond):
		probeOnce()
	}

	ticker := time.NewTicker(2500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-ticker.C:
			probeOnce()
		}
	}
}

func (s *serialServer) serialReadLoop(ctx context.Context) {
	framer := civ.NewFramer()
	buf := make([]byte, 512)
	reconnectWait := time.Duration(s.cfg.Serial.ReconnectIntervalMs) * time.Millisecond
	if reconnectWait <= 0 {
		reconnectWait = 2 * time.Second
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		default:
		}

		if !s.serial.IsOnline() {
			if err := s.serial.Open(ctx); err != nil {
				s.logger.Warn("serial open failed, retrying", "err", err)
				select {
				case <-ctx.Done():
					return
				case <-s.stopCh:
					return
				case <-time.After(reconnectWait):
					continue
				}
			}
			framer.Reset()
			s.logger.Info("serial port online")
			s.forcePTTOff("serial port reconnected")
		}

		n, err := s.serial.Read(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			default:
			}
			s.logger.Warn("serial read error", "err", err)
			s.forcePTTOff("serial read error")
			_ = s.serial.Close()
			framer.Reset()
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-time.After(reconnectWait):
			}
			continue
		}

		frames := framer.Feed(buf[:n])
		for _, frame := range frames {
			// Any valid non-echo frame originating from the real radio confirms radio power is ON.
			if len(frame) >= 6 && frame[3] == s.cfg.RealCIVByte() {
				s.lastRadioRxNano.Store(time.Now().UnixNano())
				// Passively track operating frequency from 0x03 (Read), 0x00 (Transceive), or 0x25 0x00 (Selected VFO).
				if (frame[4] == 0x03 || frame[4] == 0x00) && len(frame) == 11 {
					if hz, ok := decodeCIVBCDFreq(frame[5:10]); ok && hz > 0 {
						s.lastFreqHz.Store(hz)
					}
				} else if frame[4] == 0x25 && len(frame) == 12 && frame[5] == 0x00 {
					if hz, ok := decodeCIVBCDFreq(frame[6:11]); ok && hz > 0 {
						s.lastFreqHz.Store(hz)
					}
				}
			}
			if len(frame) >= 10 && frame[4] == 0x27 && frame[5] == 0x00 {
				s.scopeInFrags.Add(1)
			}
			outFrames := s.shim.RadioToClient(frame)
			if len(outFrames) == 0 {
				continue
			}
			s.mu.Lock()
			targets := make([]*serialClient, 0, len(s.clients))
			for _, c := range s.clients {
				if c.streamOpen {
					targets = append(targets, c)
				}
			}
			now := time.Now()
			shouldLogStats := len(targets) > 0 && (s.lastStatsTime.IsZero() || now.Sub(s.lastStatsTime) >= 5*time.Second)
			elapsed := now.Sub(s.lastStatsTime)
			if shouldLogStats {
				s.lastStatsTime = now
			}
			s.mu.Unlock()

			for _, out := range outFrames {
				// Avoid flooding debug logs with high-rate 0x27 0x00 waterfall frames.
				isScope := len(out) >= 10 && out[4] == 0x27 && out[5] == 0x00
				if isScope {
					// Count complete raw sweeps: either single-packet 01/01 or final fragment 11/11.
					if (out[7] == 0x01 && out[8] == 0x01) || (out[7] == out[8]) {
						s.scopeRawSweeps.Add(1)
					}
					if s.interp != nil && civ.IsCombinedScopeFrame(out) {
						s.interp.Push(out)
						continue
					}
					if (out[7] == 0x01 && out[8] == 0x01) || (out[7] == out[8]) {
						s.scopeOutSweeps.Add(1)
					}
				} else {
					s.logger.Debug("CIV R->C", "frame", fmt.Sprintf("%X", out))
					// Non-echo radio response (from == radio addr) signals write loop to advance immediately.
					if len(out) >= 4 && (out[3] == s.cfg.EmulatedCIVByte() || out[3] == s.cfg.RealCIVByte()) {
						select {
						case s.rxReplySig <- struct{}{}:
						default:
						}
					}
				}
				for _, c := range targets {
					s.sendCIVToClient(c, out)
				}
			}

			if shouldLogStats && elapsed > 0 && elapsed < time.Minute {
				inFrags := s.scopeInFrags.Swap(0)
				rawSweeps := s.scopeRawSweeps.Swap(0)
				outSweeps := s.scopeOutSweeps.Swap(0)
				sentRadio := s.civSentRadio.Swap(0)
				localHit := s.civLocalReply.Swap(0)
				var retx uint64
				for _, c := range targets {
					retx += c.peer.RetransmitsSent.Load()
				}
				rawFPS := float64(rawSweeps) / elapsed.Seconds()
				outFPS := float64(outSweeps) / elapsed.Seconds()
				s.lastRawFPS.Store(uint32(rawFPS*10 + 0.5))
				s.lastOutFPS.Store(uint32(outFPS*10 + 0.5))
				s.logger.Debug("serial/scope stats",
					"mode", s.cfg.Radio.SpectrumMode,
					"interp_fps", s.cfg.Radio.SpectrumInterpFPS,
					"in_frags", inFrags,
					"raw_fps", fmt.Sprintf("%.1f", rawFPS),
					"out_fps", fmt.Sprintf("%.1f", outFPS),
					"c2r_serial", sentRadio,
					"c2r_cached", localHit,
					"retx_total", retx,
				)
			}
		}
	}
}

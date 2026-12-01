package server

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/protocol"
	"ic7300-lan-bridge/internal/session"
)

const (
	maxAudioClients      = 16
	maxAudioClientsPerIP = 1
)

type audioClient struct {
	peer         *session.PeerSession
	params       StreamParams
	audioSendSeq uint16
	txWriteFn    func(s16le []byte) error

	rxFrames      atomic.Uint64
	rxPeak        atomic.Int32
	lastRxPeak    atomic.Int32
	lastStatLog   time.Time
	txFrames      atomic.Uint64
	txPeak        atomic.Int32
	lastTxPeak    atomic.Int32
	lastTxStatLog time.Time
}

type audioServer struct {
	cfg            *config.Config
	logger         *slog.Logger
	conn           *net.UDPConn
	localSID       [4]byte
	engine         hal.AudioEngine
	authCheck      func(ip net.IP) (StreamParams, bool)
	onDisconnect   func(ip net.IP, reason string)
	sessionTimings func(*session.Config)

	mu         sync.Mutex
	clients    map[string]*audioClient
	streamCtx  context.Context
	streamStop context.CancelFunc

	wg sync.WaitGroup
}

func newAudioServer(
	cfg *config.Config,
	logger *slog.Logger,
	conn *net.UDPConn,
	localIP net.IP,
	engine hal.AudioEngine,
	authCheck func(net.IP) (StreamParams, bool),
	onDisconnect func(net.IP, string),
	timings func(*session.Config),
) *audioServer {
	lport := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	return &audioServer{
		cfg:            cfg,
		logger:         logger.With("port", "audio"),
		conn:           conn,
		localSID:       protocol.MakeSID(localIP, lport),
		engine:         engine,
		authCheck:      authCheck,
		onDisconnect:   onDisconnect,
		sessionTimings: timings,
		clients:        make(map[string]*audioClient),
	}
}

func (s *audioServer) start(ctx context.Context) {
	s.mu.Lock()
	s.streamCtx, s.streamStop = context.WithCancel(ctx)
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.udpReadLoop()
	}()
}

func (s *audioServer) stop() {
	s.mu.Lock()
	if s.streamStop != nil {
		s.streamStop()
	}
	list := make([]*audioClient, 0, len(s.clients))
	for _, c := range s.clients {
		list = append(list, c)
	}
	s.clients = make(map[string]*audioClient)
	s.mu.Unlock()

	for _, c := range list {
		c.peer.Close("server shutdown")
		c.peer.Wait()
	}
	_ = s.engine.Stop()
	s.wg.Wait()
}

func (s *audioServer) disconnectByIP(ip net.IP) {
	s.mu.Lock()
	var targets []*audioClient
	for k, c := range s.clients {
		if c.peer.RemoteAddr().IP.Equal(ip) {
			delete(s.clients, k)
			targets = append(targets, c)
		}
	}
	empty := len(s.clients) == 0
	s.mu.Unlock()

	for _, c := range targets {
		c.peer.Close("control disconnected")
		c.peer.Wait()
	}
	if empty {
		_ = s.engine.Stop()
	}
}

func (s *audioServer) udpReadLoop() {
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

func (s *audioServer) getOrCreateClient(remote *net.UDPAddr) *audioClient {
	key := remote.String()
	s.mu.Lock()
	if c, ok := s.clients[key]; ok {
		s.mu.Unlock()
		return c
	}
	if len(s.clients) >= maxAudioClients {
		s.mu.Unlock()
		s.logger.Warn("audio client limit reached", "remote", key)
		return nil
	}
	perIP := 0
	for _, existing := range s.clients {
		if existing.peer.RemoteAddr().IP.Equal(remote.IP) {
			perIP++
		}
	}
	if perIP >= maxAudioClientsPerIP {
		s.mu.Unlock()
		s.logger.Warn("audio client per-IP limit reached", "remote", key)
		return nil
	}
	s.mu.Unlock()

	var params StreamParams
	if s.authCheck != nil {
		var ok bool
		params, ok = s.authCheck(remote.IP)
		if !ok {
			return nil
		}
	}

	c := &audioClient{params: params}
	scfg := session.DefaultConfig("audio", s.localSID)
	scfg.EnableIdle = false // Audio stream does not emit periodic 16B idle packets.
	if s.sessionTimings != nil {
		s.sessionTimings(&scfg)
	}

	c.peer = session.NewPeerSession(remote, scfg, session.Callbacks{
		Send: func(pkt []byte) error {
			_, err := s.conn.WriteToUDP(pkt, remote)
			return err
		},
		OnReady: func() {
			s.startAudioPipeline(c)
		},
		OnPayload: func(pkt []byte) {
			s.handleTXAudio(c, pkt)
		},
		OnDisconnect: func(reason string) {
			s.mu.Lock()
			if cur, ok := s.clients[key]; ok && cur == c {
				delete(s.clients, key)
			}
			empty := len(s.clients) == 0
			s.mu.Unlock()
			if empty {
				_ = s.engine.Stop()
			}
			if s.onDisconnect != nil {
				s.onDisconnect(c.peer.RemoteAddr().IP, reason)
			}
			s.logger.Info("audio client disconnected", "remote", key, "reason", reason)
		},
	})

	s.mu.Lock()
	s.clients[key] = c
	s.mu.Unlock()
	s.logger.Info("new audio client", "remote", key)
	return c
}

func (s *audioServer) startAudioPipeline(c *audioClient) {
	s.mu.Lock()
	ctx := s.streamCtx
	params := c.params
	s.mu.Unlock()

	if params.RxEnable {
		info, err := protocol.ParseCodec(params.RxCodec)
		if err != nil {
			s.logger.Warn("unsupported rx codec, fallback to S16LE mono", "codec", params.RxCodec)
			params.RxCodec = protocol.CodecPCM16_1Ch
			info, _ = protocol.ParseCodec(params.RxCodec)
		}
		rxFmt := hal.AudioFormat{
			SampleRate: params.RxSample,
			Channels:   uint8(info.Channels),
		}
		s.logger.Info("starting RX audio capture", "sample_rate", rxFmt.SampleRate, "channels", rxFmt.Channels, "codec", params.RxCodec)
		err = s.engine.StartRX(ctx, rxFmt, func(s16le []byte) {
			s.sendRXAudio(c, params.RxCodec, s16le)
		})
		if err != nil {
			s.logger.Error("failed to start RX audio engine", "err", err)
		}
	}

	// Only open TX playback when BOTH server config allows TX and client requested TX.
	if s.cfg.Radio.TXEnabled && params.TxEnable {
		info, err := protocol.ParseCodec(params.TxCodec)
		if err != nil {
			s.logger.Warn("unsupported tx codec", "codec", params.TxCodec)
			return
		}
		txFmt := hal.AudioFormat{
			SampleRate: params.TxSample,
			Channels:   uint8(info.Channels),
		}
		s.logger.Info("starting TX audio playback", "sample_rate", txFmt.SampleRate, "channels", txFmt.Channels, "codec", params.TxCodec)
		writeFn, err := s.engine.StartTX(ctx, txFmt)
		if err != nil {
			s.logger.Error("failed to start TX audio engine", "err", err)
			if s.onDisconnect != nil {
				s.onDisconnect(c.peer.RemoteAddr().IP, "tx engine start failed")
			}
			return
		}
		s.mu.Lock()
		c.txWriteFn = writeFn
		s.mu.Unlock()
	}
}

func (s *audioServer) sendRXAudio(c *audioClient, codec byte, s16le []byte) {
	// Measure peak amplitude of captured S16LE PCM for diagnostics (detects macOS TCC silence vs radio audio).
	var peak int32
	for i := 0; i+1 < len(s16le); i += 2 {
		v := int32(int16(binary.LittleEndian.Uint16(s16le[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak > c.rxPeak.Load() {
		c.rxPeak.Store(peak)
	}
	c.lastRxPeak.Store(peak)
	frames := c.rxFrames.Add(1)

	now := time.Now()
	s.mu.Lock()
	shouldLog := frames == 1 || now.Sub(c.lastStatLog) >= 30*time.Second
	if shouldLog {
		c.lastStatLog = now
	}
	s.mu.Unlock()
	if shouldLog {
		p := c.rxPeak.Swap(0)
		s.logger.Debug("RX audio stats", "frames", frames, "peak_s16", p, "frame_bytes", len(s16le))
	}

	wirePayload, err := protocol.EncodeFromS16LE(codec, s16le)
	if err != nil || len(wirePayload) == 0 {
		return
	}
	chunks := protocol.SplitAudioPayload(wirePayload)
	for _, chunk := range chunks {
		s.mu.Lock()
		seq := c.audioSendSeq
		c.audioSendSeq++
		s.mu.Unlock()

		pkt := protocol.AudioDataPacket{
			Ident:   protocol.AudioIdentDefault,
			SendSeq: seq,
			Data:    chunk,
		}
		_ = c.peer.SendTracked(pkt.Encode())
	}
}

func (s *audioServer) currentPeaks() (rxPeak int32, txPeak int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.clients {
		if p := c.lastRxPeak.Load(); p > rxPeak {
			rxPeak = p
		}
		if p := c.lastTxPeak.Load(); p > txPeak {
			txPeak = p
		}
	}
	return rxPeak, txPeak
}

func (s *audioServer) handleTXAudio(c *audioClient, pkt []byte) {
	// Hard read-only guard: never play TX audio when TXEnabled is false.
	if !s.cfg.Radio.TXEnabled {
		return
	}
	s.mu.Lock()
	writeFn := c.txWriteFn
	txCodec := c.params.TxCodec
	s.mu.Unlock()
	if writeFn == nil {
		return
	}

	ap, err := protocol.ParseAudioDataPacket(pkt)
	if err != nil {
		return
	}
	s16le, err := protocol.DecodeToS16LE(txCodec, ap.Data)
	if err != nil {
		return
	}

	var peak int32
	for i := 0; i+1 < len(s16le); i += 2 {
		v := int32(int16(binary.LittleEndian.Uint16(s16le[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak > c.txPeak.Load() {
		c.txPeak.Store(peak)
	}
	c.lastTxPeak.Store(peak)
	frames := c.txFrames.Add(1)
	now := time.Now()
	s.mu.Lock()
	shouldLog := frames == 1 || now.Sub(c.lastTxStatLog) >= 10*time.Second
	if shouldLog {
		c.lastTxStatLog = now
	}
	s.mu.Unlock()
	if shouldLog {
		p := c.txPeak.Swap(0)
		s.logger.Debug("TX audio stats", "frames", frames, "peak_s16", p, "frame_bytes", len(s16le))
	}

	if err := writeFn(s16le); err != nil {
		s.logger.Error("TX audio write failed", "err", err)
		if s.onDisconnect != nil {
			s.onDisconnect(c.peer.RemoteAddr().IP, "tx audio write failed")
		}
	}
}

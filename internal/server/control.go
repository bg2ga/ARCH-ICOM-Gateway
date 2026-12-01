package server

import (
	"crypto/rand"
	"crypto/subtle"
	"log/slog"
	"net"
	"sync"
	"time"

	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/protocol"
	"ic7300-lan-bridge/internal/session"
)

// StreamParams holds the audio/serial parameters negotiated in ConnInfo (0x90).
type StreamParams struct {
	ClientIP   net.IP
	ClientName string
	RxEnable   bool
	TxEnable   bool
	RxCodec    byte
	TxCodec    byte
	RxSample   uint32
	TxSample   uint32
	TxBufferMs uint32
}

type controlClient struct {
	peer           *session.PeerSession
	authenticated  bool
	streaming      bool
	clientName     string
	tokRequest     [2]byte
	token          [4]byte
	lastTokenRenew time.Time
	params         StreamParams
}

const (
	maxControlClients      = 64
	maxControlClientsPerIP = 1
)

type controlServer struct {
	cfg      *config.Config
	logger   *slog.Logger
	conn     *net.UDPConn
	localSID [4]byte
	guid     [16]byte
	authUser string
	authPass string

	civPortFn   func() uint16
	audioPortFn func() uint16
	radioOnline func() bool

	onStreamStart func(p StreamParams)
	onStreamStop  func(clientIP net.IP)

	// Overridable timings for fast unit/E2E tests.
	sessionTimings func(*session.Config)

	mu      sync.Mutex
	clients map[string]*controlClient // keyed by remote UDPAddr.String()
	active  *controlClient            // currently streaming client (single-operator exclusive)
}

func newControlServer(
	cfg *config.Config,
	logger *slog.Logger,
	conn *net.UDPConn,
	localIP net.IP,
	civPortFn func() uint16,
	audioPortFn func() uint16,
	radioOnline func() bool,
	onStreamStart func(StreamParams),
	onStreamStop func(net.IP),
	timings func(*session.Config),
) *controlServer {
	lport := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	return &controlServer{
		cfg:            cfg,
		logger:         logger.With("port", "control"),
		authUser:       cfg.Auth.Username,
		authPass:       cfg.Auth.Password,
		conn:           conn,
		localSID:       protocol.MakeSID(localIP, lport),
		guid:           protocol.MakeMACGUID(cfg.MACBytes()),
		civPortFn:      civPortFn,
		audioPortFn:    audioPortFn,
		radioOnline:    radioOnline,
		onStreamStart:  onStreamStart,
		onStreamStop:   onStreamStop,
		sessionTimings: timings,
		clients:        make(map[string]*controlClient),
	}
}

func (s *controlServer) setGatewayCredentials(username, password string) {
	s.mu.Lock()
	s.authUser = username
	s.authPass = password
	s.mu.Unlock()
}

func (s *controlServer) activeClientInfo() (connected bool, name string, ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.authenticated && s.active.streaming {
		return true, s.active.clientName, s.active.peer.RemoteAddr().IP.String()
	}
	return false, "", ""
}

func (s *controlServer) isAuthorizedIP(ip net.IP) (StreamParams, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.authenticated && s.active.streaming && s.active.peer.RemoteAddr().IP.Equal(ip) {
		return s.active.params, true
	}
	return StreamParams{}, false
}

func (s *controlServer) run() {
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

func (s *controlServer) closeAll() {
	s.mu.Lock()
	list := make([]*controlClient, 0, len(s.clients))
	for _, c := range s.clients {
		list = append(list, c)
	}
	s.clients = make(map[string]*controlClient)
	s.active = nil
	s.mu.Unlock()

	for _, c := range list {
		c.peer.Close("server shutdown")
		c.peer.Wait()
	}
}

func (s *controlServer) getOrCreateClient(remote *net.UDPAddr) *controlClient {
	key := remote.String()
	s.mu.Lock()
	if c, ok := s.clients[key]; ok {
		s.mu.Unlock()
		return c
	}
	if len(s.clients) >= maxControlClients {
		s.mu.Unlock()
		s.logger.Warn("control client limit reached", "remote", key, "limit", maxControlClients)
		return nil
	}
	perIP := 0
	for _, existing := range s.clients {
		if existing.peer.RemoteAddr().IP.Equal(remote.IP) {
			perIP++
		}
	}
	if perIP >= maxControlClientsPerIP {
		s.mu.Unlock()
		s.logger.Warn("control client per-IP limit reached", "remote", key, "limit", maxControlClientsPerIP)
		return nil
	}

	c := &controlClient{}
	scfg := session.DefaultConfig("control", s.localSID)
	scfg.DelayIdleUntilTracked = true // Guarantee Login reply (0x60) is seq=1.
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
			s.removeClient(key, c, reason)
		},
	})
	s.clients[key] = c
	s.mu.Unlock()

	s.logger.Info("new control client", "remote", key)
	return c
}

func (s *controlServer) removeClient(key string, c *controlClient, reason string) {
	var stopIP net.IP
	s.mu.Lock()
	if cur, ok := s.clients[key]; ok && cur == c {
		delete(s.clients, key)
	}
	if s.active == c {
		s.active = nil
		stopIP = c.peer.RemoteAddr().IP
	}
	s.mu.Unlock()

	s.logger.Info("control client disconnected", "remote", key, "reason", reason)
	if stopIP != nil && s.onStreamStop != nil {
		s.onStreamStop(stopIP)
	}
}

func (s *controlServer) handlePayload(c *controlClient, pkt []byte) {
	switch len(pkt) {
	case protocol.LoginSize:
		s.handleLogin(c, pkt)
	case protocol.TokenSize:
		s.handleToken(c, pkt)
	case protocol.ConnInfoSize:
		s.handleConnInfoRequest(c, pkt)
	}
}

func (s *controlServer) handleLogin(c *controlClient, pkt []byte) {
	req, err := protocol.ParseLoginRequest(pkt)
	if err != nil {
		s.logger.Warn("malformed login packet", "err", err)
		return
	}

	s.mu.Lock()
	username := s.authUser
	password := s.authPass
	s.mu.Unlock()
	wantUser := protocol.EncodePasscode(username)
	wantPass := protocol.EncodePasscode(password)
	userOK := subtle.ConstantTimeCompare(req.Username[:], wantUser[:]) == 1
	passOK := subtle.ConstantTimeCompare(req.Password[:], wantPass[:]) == 1
	allowed := userOK && passOK

	var tok [4]byte
	_, _ = rand.Read(tok[:])

	s.mu.Lock()
	c.authenticated = allowed
	c.clientName = req.ClientName
	c.tokRequest = req.TokRequest
	c.token = tok
	c.lastTokenRenew = time.Now()
	s.mu.Unlock()

	if allowed {
		s.logger.Info("login accepted", "remote", c.peer.RemoteAddr().String(), "client", req.ClientName)
	} else {
		s.logger.Warn("login rejected: invalid credentials", "remote", c.peer.RemoteAddr().String())
	}

	reply := protocol.LoginReply{
		InnerSeq:       req.InnerSeq,
		TokRequest:     req.TokRequest,
		Token:          tok,
		Allowed:        allowed,
		ConnectionType: s.cfg.Radio.ConnectionType,
		FlagByte80:     0x01,
	}
	_ = c.peer.SendTracked(reply.Encode())
	if allowed {
		c.peer.StartIdle()
	}
}

func (s *controlServer) handleToken(c *controlClient, pkt []byte) {
	req, err := protocol.ParseTokenPacket(pkt)
	if err != nil || req.RequestReply != protocol.ReqReplyRequest {
		return
	}

	s.mu.Lock()
	authed := c.authenticated
	tokReq := c.tokRequest
	tok := c.token
	s.mu.Unlock()

	if !authed {
		resp := protocol.TokenPacket{
			RequestReply: protocol.ReqReplyReply,
			RequestType:  req.RequestType,
			InnerSeq:     req.InnerSeq,
			TokRequest:   req.TokRequest,
			Token:        req.Token,
			GUID:         s.guid,
			Response:     protocol.ErrorRejected,
		}
		_ = c.peer.SendTracked(resp.Encode())
		return
	}

	tokenMatch := req.TokRequest == tokReq && req.Token == tok

	switch req.RequestType {
	case protocol.TokenTypeCreate: // 0x02
		// Reply 0x40 (type=0x02), then Capabilities (0xA8), then ConnInfo (0x90, current busy status).
		ack := protocol.TokenPacket{
			RequestReply: protocol.ReqReplyReply,
			RequestType:  protocol.TokenTypeCreate,
			InnerSeq:     req.InnerSeq,
			TokRequest:   tokReq,
			Token:        tok,
			GUID:         s.guid,
			Response:     protocol.ErrorOK,
		}
		_ = c.peer.SendTracked(ack.Encode())
		s.sendCapabilities(c, req.InnerSeq)
		s.sendConnInfo(c)

	case protocol.TokenTypeRenew: // 0x05 (second auth + periodic 60s renewal)
		respCode := protocol.ErrorOK
		if !tokenMatch {
			respCode = protocol.ErrorRejected
		} else {
			s.mu.Lock()
			c.lastTokenRenew = time.Now()
			s.mu.Unlock()
		}
		ack := protocol.TokenPacket{
			RequestReply: protocol.ReqReplyReply,
			RequestType:  protocol.TokenTypeRenew,
			InnerSeq:     req.InnerSeq,
			TokRequest:   tokReq,
			Token:        tok,
			GUID:         s.guid,
			Response:     respCode,
		}
		_ = c.peer.SendTracked(ack.Encode())

	case protocol.TokenTypeStreamDisconnect: // 0x04
		ack := protocol.TokenPacket{
			RequestReply: protocol.ReqReplyReply,
			RequestType:  protocol.TokenTypeStreamDisconnect,
			InnerSeq:     req.InnerSeq,
			TokRequest:   tokReq,
			Token:        tok,
			GUID:         s.guid,
			Response:     protocol.ErrorOK,
		}
		_ = c.peer.SendTracked(ack.Encode())
		var stopIP net.IP
		s.mu.Lock()
		c.streaming = false
		if s.active == c {
			s.active = nil
			stopIP = c.peer.RemoteAddr().IP
		}
		s.mu.Unlock()
		if stopIP != nil && s.onStreamStop != nil {
			s.onStreamStop(stopIP)
		}
		s.sendConnInfo(c)

	case protocol.TokenTypeDeauth: // 0x01
		ack := protocol.TokenPacket{
			RequestReply: protocol.ReqReplyReply,
			RequestType:  protocol.TokenTypeDeauth,
			InnerSeq:     req.InnerSeq,
			TokRequest:   tokReq,
			Token:        tok,
			GUID:         s.guid,
			Response:     protocol.ErrorOK,
		}
		_ = c.peer.SendTracked(ack.Encode())
		var stopIP net.IP
		s.mu.Lock()
		c.streaming = false
		c.authenticated = false
		if s.active == c {
			s.active = nil
			stopIP = c.peer.RemoteAddr().IP
		}
		s.mu.Unlock()
		if stopIP != nil && s.onStreamStop != nil {
			s.onStreamStop(stopIP)
		}
	}
}

func (s *controlServer) sendCapabilities(c *controlClient, innerSeq [2]byte) {
	s.mu.Lock()
	tokReq := c.tokRequest
	tok := c.token
	s.mu.Unlock()

	txSample := [2]byte{0x00, 0x00}
	if s.cfg.Radio.TXEnabled {
		txSample = [2]byte{0x01, 0x8B}
	}
	civAddr := s.cfg.RealCIVByte()
	if s.cfg.Radio.EnableMK2Shim {
		civAddr = s.cfg.EmulatedCIVByte()
	}

	capPkt := protocol.CapabilitiesPacket{
		InnerSeq:   innerSeq,
		TokRequest: tokReq,
		Token:      tok,
		Radios: []protocol.RadioCapability{
			{
				GUID:     s.guid,
				Name:     s.cfg.Radio.EmulatedModel,
				Audio:    "ICOM_VAUDIO",
				ConnType: [2]byte{0x3F, 0x07}, // Ethernet
				CIVAddr:  civAddr,
				RxSample: [2]byte{0x01, 0x8B},
				TxSample: txSample,
				EnableA:  0x01,
				EnableB:  0x01,
				EnableC:  0x01,
				BaudRate: s.cfg.Radio.BaudRate,
				CapF:     [2]byte{0x01, 0x50},
				CapG:     [2]byte{0x90, 0x01},
			},
		},
	}
	_ = c.peer.SendTracked(capPkt.Encode())
}

func (s *controlServer) sendConnInfo(c *controlClient) {
	s.mu.Lock()
	tokReq := c.tokRequest
	tok := c.token
	active := s.active
	var computer string
	var ip net.IP
	busy := uint32(0)
	if s.radioOnline != nil && !s.radioOnline() {
		busy = 2
	} else if active != nil && active.streaming {
		busy = 1
		computer = active.clientName
		ip = active.peer.RemoteAddr().IP
	}
	s.mu.Unlock()

	pkt := protocol.ConnInfoReply{
		TokRequest: tokReq,
		Token:      tok,
		GUID:       s.guid,
		Name:       s.cfg.Radio.EmulatedModel,
		Busy:       busy,
		Computer:   computer,
		IPAddress:  ip,
	}
	_ = c.peer.SendTracked(pkt.Encode())
}

func (s *controlServer) handleConnInfoRequest(c *controlClient, pkt []byte) {
	req, err := protocol.ParseConnInfoRequest(pkt)
	if err != nil {
		return
	}

	s.mu.Lock()
	if !c.authenticated {
		s.mu.Unlock()
		return
	}
	tokReq := c.tokRequest
	tok := c.token

	// Single-operator exclusivity: reject if another client is actively streaming.
	if s.active != nil && s.active != c && s.active.streaming {
		s.mu.Unlock()
		st := protocol.StatusPacket{
			InnerSeq:   req.InnerSeq,
			TokRequest: tokReq,
			Token:      tok,
			GUID:       s.guid,
			Error:      protocol.ErrorRejected,
		}
		_ = c.peer.SendTracked(st.Encode())
		s.sendConnInfo(c)
		return
	}

	rxCodec := req.RxCodec
	if rxCodec == 0 {
		rxCodec = protocol.CodecPCM16_1Ch
	}
	txCodec := req.TxCodec
	if txCodec == 0 {
		txCodec = protocol.CodecPCM16_1Ch
	}
	rxSample := req.RxSample
	if rxSample == 0 {
		rxSample = 48000
	}
	txSample := req.TxSample
	if txSample == 0 {
		txSample = 48000
	}

	params := StreamParams{
		ClientIP:   c.peer.RemoteAddr().IP,
		ClientName: c.clientName,
		RxEnable:   req.RxEnable != 0,
		TxEnable:   req.TxEnable != 0 && s.cfg.Radio.TXEnabled,
		RxCodec:    rxCodec,
		TxCodec:    txCodec,
		RxSample:   rxSample,
		TxSample:   txSample,
		TxBufferMs: req.TxBufferMs,
	}
	c.streaming = true
	c.params = params
	s.active = c
	s.mu.Unlock()

	s.logger.Info("stream requested",
		"remote", c.peer.RemoteAddr().String(),
		"rxCodec", rxCodec, "txCodec", txCodec,
		"rxSample", rxSample, "txSample", txSample,
		"txAllowed", params.TxEnable,
	)

	if s.onStreamStart != nil {
		s.onStreamStart(params)
	}

	// Send Status (0x50) first (wfview/RS-BA1/SDR-Control read civPort & audioPort from it),
	// then ConnInfo (0x90, busy=1) (kappanhang waits for 0x90 busy=1).
	st := protocol.StatusPacket{
		InnerSeq:   req.InnerSeq,
		TokRequest: tokReq,
		Token:      tok,
		GUID:       s.guid,
		Error:      protocol.ErrorOK,
		CivPort:    s.civPortFn(),
		AudioPort:  s.audioPortFn(),
	}
	_ = c.peer.SendTracked(st.Encode())
	s.sendConnInfo(c)
}

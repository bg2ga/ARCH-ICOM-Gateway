package test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"testing"
	"time"

	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/protocol"
	"ic7300-lan-bridge/internal/server"
	"ic7300-lan-bridge/internal/session"
	"ic7300-lan-bridge/test/mockclient"
)

func startTestBridge(t *testing.T, mutate func(*config.Config)) (*server.Bridge, *hal.MockIC7300, *hal.MockAudioEngine) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.BindAddr = "127.0.0.1"
	cfg.ControlPort = 0
	cfg.SerialPort = 0
	cfg.AudioPort = 0
	cfg.Radio.EmulatedModel = "IC-7300MK2"
	cfg.Radio.EmulatedCIVAddr = "0xB6"
	cfg.Radio.RealCIVAddr = "0x94"
	cfg.Radio.EnableMK2Shim = true
	cfg.Auth.Username = "testuser"
	cfg.Auth.Password = "test-pass-1"
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("invalid test config: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mockRadio := hal.NewMockIC7300(cfg.RealCIVByte())
	mockAudio := hal.NewMockAudioEngine()

	bridge := server.NewBridge(cfg, logger, mockRadio, mockAudio)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		bridge.Stop()
	})
	if err := bridge.Start(ctx); err != nil {
		t.Fatalf("bridge start: %v", err)
	}
	return bridge, mockRadio, mockAudio
}

func TestE2E_KappanhangMode_CATShimSafetyAnd48kAudio(t *testing.T) {
	bridge, _, _ := startTestBridge(t, nil)

	// 1. Control port (50001) handshake + Login.
	ctrl, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	if err := ctrl.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}

	loginPkt, tokReq := mockclient.BuildLoginPacket("testuser", "test-pass-1", "icom-pc", 0)
	if err := ctrl.SendTracked(loginPkt); err != nil {
		t.Fatal(err)
	}

	// kappanhang strictly expects Login reply (0x60) to have header seq == 1!
	loginReply, err := ctrl.ReadMatching(time.Second, func(b []byte) bool {
		return len(b) == protocol.LoginReplySize
	})
	if err != nil {
		t.Fatalf("wait login reply: %v", err)
	}
	if binary.LittleEndian.Uint16(loginReply[6:8]) != 1 {
		t.Fatalf("login reply seq = %d, want 1", binary.LittleEndian.Uint16(loginReply[6:8]))
	}
	if string(loginReply[0x40:0x44]) != "FTTH" {
		t.Fatalf("connection = %q, want FTTH", string(loginReply[0x40:0x44]))
	}
	if !bytes.Equal(loginReply[0x1A:0x1C], tokReq[:]) {
		t.Fatalf("tokRequest mismatch")
	}
	var token [4]byte
	copy(token[:], loginReply[0x1C:0x20])

	// 2. Send Auth 0x02 + Auth 0x05 (kappanhang order).
	if err := ctrl.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeCreate, 1, tokReq, token)); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeRenew, 2, tokReq, token)); err != nil {
		t.Fatal(err)
	}

	var guid [16]byte
	var gotCap, gotAuth5 bool
	deadline := time.Now().Add(2 * time.Second)
	for !(gotCap && gotAuth5) && time.Now().Before(deadline) {
		pkt, err := ctrl.ReadPacket(time.Second)
		if err != nil {
			t.Fatalf("wait cap/auth5: %v", err)
		}
		if len(pkt) == protocol.CapabilitiesSingleSize {
			copy(guid[:], pkt[0x42:0x52])
			if string(bytes.TrimRight(pkt[0x52:0x72], "\x00")) != "IC-7300MK2" {
				t.Fatalf("emulated model = %q", string(bytes.TrimRight(pkt[0x52:0x72], "\x00")))
			}
			if pkt[0x94] != 0xB6 {
				t.Fatalf("cap civ addr = %02x, want b6", pkt[0x94])
			}
			// Read-only mode: txsample must be 0x0000.
			if pkt[0x97] != 0x00 || pkt[0x98] != 0x00 {
				t.Fatalf("txsample should be disabled in read-only mode, got %x", pkt[0x97:0x99])
			}
			gotCap = true
		}
		if len(pkt) == protocol.TokenSize && pkt[0x15] == protocol.TokenTypeRenew {
			gotAuth5 = true
		}
	}
	if !gotCap || !gotAuth5 {
		t.Fatalf("missing cap(%v) or auth5(%v)", gotCap, gotAuth5)
	}

	// 3. Send ConnInfo (0x90) requesting 48kHz S16LE 1ch audio.
	connReq := mockclient.BuildConnInfoRequest(
		3, tokReq, token, guid, "IC-7300MK2", "testuser",
		1, 1, protocol.CodecPCM16_1Ch, protocol.CodecPCM16_1Ch,
		48000, 48000,
		uint16(bridge.SerialAddr().Port), uint16(bridge.AudioAddr().Port),
	)
	if err := ctrl.SendTracked(connReq); err != nil {
		t.Fatal(err)
	}
	// Expect ConnInfo reply (0x90) with busy == 1.
	ciReply, err := ctrl.ReadMatching(time.Second, func(b []byte) bool {
		return len(b) == protocol.ConnInfoSize && binary.LittleEndian.Uint32(b[0x60:0x64]) == 1
	})
	if err != nil {
		t.Fatalf("wait conninfo busy=1: %v", err)
	}
	if string(bytes.TrimRight(ciReply[0x40:0x60], "\x00")) != "IC-7300MK2" {
		t.Fatalf("conninfo name mismatch")
	}

	// 4. Open Serial stream (50002) with kappanhang magic=0x05.
	ser, err := mockclient.DialStream(bridge.SerialAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer ser.Close()
	if err := ser.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	openPkt := protocol.OpenClosePacket{CivSeq: 0, Magic: 0x05}.Encode()
	if err := ser.SendTracked(openPkt); err != nil {
		t.Fatal(err)
	}

	sendCIV := func(civSeq uint16, frame []byte) {
		p := protocol.CivDataPacket{CivSeq: civSeq, Data: frame}.Encode()
		if err := ser.SendTracked(p); err != nil {
			t.Fatal(err)
		}
	}
	expectCIV := func(pred func([]byte) bool) []byte {
		pkt, err := ser.ReadMatching(time.Second, func(b []byte) bool {
			cp, err := protocol.ParseCivDataPacket(b)
			if err != nil {
				return false
			}
			return pred(cp.Data)
		})
		if err != nil {
			t.Fatalf("expectCIV timeout: %v", err)
		}
		cp, _ := protocol.ParseCivDataPacket(pkt)
		return cp.Data
	}

	// 4a. Read frequency addressed to IC-7300MK2 (0xB6) -> translated to 0x94 and back to 0xB6!
	sendCIV(1, []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x03, 0xFD})
	freqReply := expectCIV(func(d []byte) bool { return len(d) == 11 && d[3] == 0xB6 && d[4] == 0x03 })
	if !bytes.Equal(freqReply[5:10], []byte{0x00, 0x40, 0x07, 0x14, 0x00}) {
		t.Fatalf("unexpected freq reply: %x", freqReply)
	}

	// 4b. Set MK2 DATA1 Mod Input (1A 05 00 85) = LAN (0x05) -> mapped to 7300 (00 67 = 03) -> read back returns LAN (0x05).
	sendCIV(2, []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0x05, 0x00, 0x85, 0x05, 0xFD})
	_ = expectCIV(func(d []byte) bool { return len(d) == 6 && d[3] == 0xB6 && d[4] == 0xFB })
	sendCIV(3, []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0x05, 0x00, 0x85, 0xFD})
	modReply := expectCIV(func(d []byte) bool { return len(d) == 10 && d[3] == 0xB6 && d[4] == 0x1A && d[7] == 0x85 })
	if modReply[8] != 0x05 {
		t.Fatalf("expected MK2 LAN(0x05), got %x", modReply)
	}

	// 4c. Safety guards: dangerous factory cmd (1A D0) and read-only PTT ON (1C 00 01) MUST be blocked with FA.
	sendCIV(4, []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0xD0, 0x01, 0xFD})
	_ = expectCIV(func(d []byte) bool { return len(d) == 6 && d[4] == 0xFA })
	sendCIV(5, []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0x01, 0xFD})
	_ = expectCIV(func(d []byte) bool { return len(d) == 6 && d[4] == 0xFA })
	if bridge.Shim().BlockedDangerous.Load() != 1 || bridge.Shim().BlockedTX.Load() != 1 {
		t.Fatalf("expected blocked counters 1/1, got %d/%d", bridge.Shim().BlockedDangerous.Load(), bridge.Shim().BlockedTX.Load())
	}

	// 5. Open Audio stream (50003) and verify 48kHz S16LE 1364B + 556B chunks arrive.
	aud, err := mockclient.DialStream(bridge.AudioAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer aud.Close()
	if err := aud.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}

	got1364, got556 := false, false
	audDeadline := time.Now().Add(time.Second)
	for !(got1364 && got556) && time.Now().Before(audDeadline) {
		pkt, err := aud.ReadPacket(500 * time.Millisecond)
		if err != nil {
			t.Fatalf("read audio: %v", err)
		}
		ap, err := protocol.ParseAudioDataPacket(pkt)
		if err != nil {
			continue
		}
		if len(ap.Data) == 1364 {
			got1364 = true
		}
		if len(ap.Data) == 556 {
			got556 = true
		}
	}
	if !got1364 || !got556 {
		t.Fatalf("expected 1364+556 audio chunks, got 1364=%v 556=%v", got1364, got556)
	}
}

func TestE2E_WfviewMode_SpectrumReassembleAndULaw8k(t *testing.T) {
	bridge, _, _ := startTestBridge(t, func(c *config.Config) {
		c.Radio.SpectrumMode = config.SpectrumReassemble
	})

	ctrl, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	if err := ctrl.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}

	loginPkt, tokReq := mockclient.BuildLoginPacket("testuser", "test-pass-1", "SDR-Control", 0)
	_ = ctrl.SendTracked(loginPkt)
	loginReply, err := ctrl.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.LoginReplySize })
	if err != nil {
		t.Fatal(err)
	}
	var token [4]byte
	copy(token[:], loginReply[0x1C:0x20])

	// wfview sends ONLY 0x02, then waits for Capabilities (0xA8) and ConnInfo (0x90, busy=0).
	_ = ctrl.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeCreate, 1, tokReq, token))

	var guid [16]byte
	var gotCap, gotFree bool
	for !(gotCap && gotFree) {
		pkt, err := ctrl.ReadPacket(time.Second)
		if err != nil {
			t.Fatalf("wait wfview cap/free: %v", err)
		}
		if len(pkt) == protocol.CapabilitiesSingleSize {
			copy(guid[:], pkt[0x42:0x52])
			gotCap = true
		}
		if len(pkt) == protocol.ConnInfoSize && binary.LittleEndian.Uint32(pkt[0x60:0x64]) == 0 {
			gotFree = true
		}
	}

	// Request 8kHz G.711 u-Law mono audio (0x01).
	connReq := mockclient.BuildConnInfoRequest(
		2, tokReq, token, guid, "IC-7300MK2", "testuser",
		1, 0, protocol.CodecULaw1Ch, 0,
		8000, 0, 0, 0,
	)
	_ = ctrl.SendTracked(connReq)

	// wfview extracts server serial/audio ports from Status (0x50)!
	statusPkt, err := ctrl.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.StatusSize })
	if err != nil {
		t.Fatalf("wait 0x50 status: %v", err)
	}
	civPort := binary.BigEndian.Uint16(statusPkt[0x42:0x44])
	audioPort := binary.BigEndian.Uint16(statusPkt[0x46:0x48])
	if int(civPort) != bridge.SerialAddr().Port || int(audioPort) != bridge.AudioAddr().Port {
		t.Fatalf("status ports (%d,%d) != actual (%d,%d)", civPort, audioPort, bridge.SerialAddr().Port, bridge.AudioAddr().Port)
	}

	// Open 50002 with wfview magic=0x04 and enable 0x27 scope output.
	ser, err := mockclient.DialStream(bridge.SerialAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer ser.Close()
	if err := ser.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	_ = ser.SendTracked(protocol.OpenClosePacket{CivSeq: 0, Magic: 0x04}.Encode())
	_ = ser.SendTracked(protocol.CivDataPacket{CivSeq: 1, Data: []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x27, 0x11, 0x01, 0xFD}}.Encode())

	// Expect reassembled 497-byte single LAN spectrum frame (seq=01, max=01)!
	pkt, err := ser.ReadMatching(2*time.Second, func(b []byte) bool {
		cp, err := protocol.ParseCivDataPacket(b)
		return err == nil && len(cp.Data) == 497 && cp.Data[4] == 0x27 && cp.Data[5] == 0x00
	})
	if err != nil {
		t.Fatalf("expected 497B reassembled spectrum frame: %v", err)
	}
	cp, _ := protocol.ParseCivDataPacket(pkt)
	if cp.Data[3] != 0xB6 || cp.Data[7] != 0x01 || cp.Data[8] != 0x01 {
		t.Fatalf("bad spectrum header: %x", cp.Data[:10])
	}

	// Open 50003 and verify 8kHz u-Law 160-byte frames arrive.
	aud, err := mockclient.DialStream(bridge.AudioAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer aud.Close()
	if err := aud.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	ulawPkt, err := aud.ReadMatching(time.Second, func(b []byte) bool {
		ap, err := protocol.ParseAudioDataPacket(b)
		return err == nil && len(ap.Data) == 160
	})
	if err != nil {
		t.Fatalf("expected 160B 8kHz u-Law frame: %v", err)
	}
	ap, _ := protocol.ParseAudioDataPacket(ulawPkt)
	pcm, err := protocol.DecodeToS16LE(protocol.CodecULaw1Ch, ap.Data)
	if err != nil || len(pcm) != 320 {
		t.Fatalf("decode u-Law failed: err=%v len=%d", err, len(pcm))
	}
}

func TestE2E_InvalidCredentialsAndStaleReconnect(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.BindAddr = "127.0.0.1"
	cfg.ControlPort = 0
	cfg.SerialPort = 0
	cfg.AudioPort = 0
	cfg.Radio.EmulatedModel = "IC-7300MK2"
	cfg.Radio.EmulatedCIVAddr = "0xB6"
	cfg.Radio.RealCIVAddr = "0x94"
	cfg.Radio.EnableMK2Shim = true
	cfg.Auth.Username = "testuser"
	cfg.Auth.Password = "test-pass-2"

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bridge := server.NewBridge(cfg, logger, hal.NewMockIC7300(0x94), hal.NewMockAudioEngine())
	// Accelerate stale timeout to 300ms for fast reconnect testing.
	bridge.SessionTimings = func(sc *session.Config) {
		sc.StaleTimeout = 300 * time.Millisecond
		sc.PingInterval = 50 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		bridge.Stop()
	}()
	if err := bridge.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Wrong password must get 0xFF FF FF FE error.
	bad, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	lp, _ := mockclient.BuildLoginPacket("testuser", "test-pass-3", "bad-client", 0)
	_ = bad.SendTracked(lp)
	resp, err := bad.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.LoginReplySize })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(resp[0x30:0x34], protocol.LoginErrorInvalidCreds[:]) {
		t.Fatalf("expected invalid creds error, got %x", resp[0x30:0x34])
	}
	_ = bad.Close()

	// 2. Valid client logs in, requests stream, then crashes abruptly without Disconnect.
	c1, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	lp1, tr1 := mockclient.BuildLoginPacket("testuser", "test-pass-2", "client-1", 0)
	_ = c1.SendTracked(lp1)
	lr1, err := c1.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.LoginReplySize })
	if err != nil {
		t.Fatal(err)
	}
	var tok1 [4]byte
	copy(tok1[:], lr1[0x1C:0x20])
	_ = c1.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeCreate, 1, tr1, tok1))
	cap1, err := c1.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.CapabilitiesSingleSize })
	if err != nil {
		t.Fatal(err)
	}
	var guid [16]byte
	copy(guid[:], cap1[0x42:0x52])
	_ = c1.SendTracked(mockclient.BuildConnInfoRequest(2, tr1, tok1, guid, "IC-7300MK2", "testuser", 1, 0, protocol.CodecPCM16_1Ch, 0, 16000, 0, 0, 0))
	_, err = c1.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.StatusSize })
	if err != nil {
		t.Fatal(err)
	}

	// Test retransmit request for seq=1 (Login reply) before dropping.
	_ = c1.SendUntracked(protocol.EncodeRetransmitSingle(1, c1.LocalSID, c1.RemoteSID))
	retx, err := c1.ReadMatching(time.Second, func(b []byte) bool {
		return len(b) == protocol.LoginReplySize && binary.LittleEndian.Uint16(b[6:8]) == 1
	})
	if err != nil || !bytes.Equal(retx, lr1) {
		t.Fatalf("retransmit of seq=1 failed: err=%v", err)
	}

	// Simulate abrupt client crash.
	_ = c1.DropWithoutDisconnect()
	time.Sleep(450 * time.Millisecond)

	// 3. New client must be able to take over cleanly after stale cleanup.
	c2, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err := c2.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	lp2, tr2 := mockclient.BuildLoginPacket("testuser", "test-pass-2", "client-2", 0)
	_ = c2.SendTracked(lp2)
	lr2, err := c2.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.LoginReplySize })
	if err != nil {
		t.Fatal(err)
	}
	var tok2 [4]byte
	copy(tok2[:], lr2[0x1C:0x20])
	_ = c2.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeCreate, 1, tr2, tok2))
	ciFree, err := c2.ReadMatching(time.Second, func(b []byte) bool {
		return len(b) == protocol.ConnInfoSize && binary.LittleEndian.Uint32(b[0x60:0x64]) == 0
	})
	if err != nil || len(ciFree) != protocol.ConnInfoSize {
		t.Fatalf("expected radio free (busy=0) for client-2 after stale cleanup: %v", err)
	}
}

func TestE2E_TXAudioEnabledMockLoopback(t *testing.T) {
	bridge, _, mockAudio := startTestBridge(t, func(c *config.Config) {
		c.Radio.TXEnabled = true // Offline mock only!
	})

	ctrl, err := mockclient.DialStream(bridge.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	if err := ctrl.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}
	lp, tr := mockclient.BuildLoginPacket("testuser", "test-pass-1", "tx-test", 0)
	_ = ctrl.SendTracked(lp)
	lr, err := ctrl.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.LoginReplySize })
	if err != nil {
		t.Fatal(err)
	}
	var tok [4]byte
	copy(tok[:], lr[0x1C:0x20])
	_ = ctrl.SendTracked(mockclient.BuildTokenPacket(protocol.TokenTypeCreate, 1, tr, tok))
	capPkt, err := ctrl.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.CapabilitiesSingleSize })
	if err != nil {
		t.Fatal(err)
	}
	var guid [16]byte
	copy(guid[:], capPkt[0x42:0x52])
	_ = ctrl.SendTracked(mockclient.BuildConnInfoRequest(2, tr, tok, guid, "IC-7300MK2", "testuser",
		0, 1, protocol.CodecPCM16_1Ch, protocol.CodecPCM16_1Ch, 16000, 16000, 0, 0))
	_, err = ctrl.ReadMatching(time.Second, func(b []byte) bool { return len(b) == protocol.StatusSize })
	if err != nil {
		t.Fatal(err)
	}

	aud, err := mockclient.DialStream(bridge.AudioAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer aud.Close()
	if err := aud.Handshake(time.Second); err != nil {
		t.Fatal(err)
	}

	// Send one 16kHz 20ms S16LE TX frame (640 bytes) to server.
	txPayload := make([]byte, 640)
	for i := 0; i < len(txPayload); i += 2 {
		binary.LittleEndian.PutUint16(txPayload[i:i+2], uint16(i))
	}
	txPkt := protocol.AudioDataPacket{Ident: protocol.AudioIdentDefault, SendSeq: 1, Data: txPayload}.Encode()
	if err := aud.SendTracked(txPkt); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		frames := mockAudio.TXFrames()
		if len(frames) > 0 {
			if !bytes.Equal(frames[0], txPayload) {
				t.Fatalf("TX PCM payload mismatch")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("did not receive TX PCM frame in MockAudioEngine")
}

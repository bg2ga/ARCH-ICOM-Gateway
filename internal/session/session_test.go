package session

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"

	"ic7300-lan-bridge/internal/protocol"
)

func TestRxOrderWraparoundAndGapRecovery(t *testing.T) {
	o := NewRxOrder(50 * time.Millisecond)
	t0 := time.Now()

	// Start near uint16 wraparound: 0xFFFE, skip 0xFFFF, deliver 0x0001 and 0x0002, then late 0xFFFF.
	got := o.Push(0xFFFE, []byte("A"), t0)
	if len(got) != 1 || string(got[0]) != "A" {
		t.Fatalf("first push got %v", got)
	}

	// Out-of-order 0x0001 (0xFFFF missing; note 0x0000 is skipped by nextSeq).
	if got := o.Push(0x0001, []byte("C"), t0); len(got) != 0 {
		t.Fatalf("expected buffered, got %v", got)
	}
	if got := o.Push(0x0002, []byte("D"), t0); len(got) != 0 {
		t.Fatalf("expected buffered, got %v", got)
	}

	ranges, ready := o.PollRetransmits(t0.Add(10 * time.Millisecond))
	if len(ready) != 0 || len(ranges) != 1 || ranges[0] != (protocol.SeqRange{Start: 0xFFFF, End: 0xFFFF}) {
		t.Fatalf("expected retransmit for 0xFFFF, got ranges=%+v ready=%v", ranges, ready)
	}

	// Missing 0xFFFF arrives -> should flush B, C, D in exact order!
	got = o.Push(0xFFFF, []byte("B"), t0.Add(20*time.Millisecond))
	if len(got) != 3 || string(got[0]) != "B" || string(got[1]) != "C" || string(got[2]) != "D" {
		t.Fatalf("expected B,C,D got %q %q %q (len=%d)", got[0], got[1], got[2], len(got))
	}
}

func TestRxOrderGivesUpOnPermanentLoss(t *testing.T) {
	o := NewRxOrder(20 * time.Millisecond)
	t0 := time.Now()

	_ = o.Push(1, []byte("1"), t0)
	_ = o.Push(3, []byte("3"), t0) // seq 2 permanently lost

	var delivered [][]byte
	for i := 0; i < 6; i++ {
		_, ready := o.PollRetransmits(t0.Add(time.Duration(i*30) * time.Millisecond))
		delivered = append(delivered, ready...)
	}
	if len(delivered) != 1 || string(delivered[0]) != "3" {
		t.Fatalf("expected seq 3 delivered after giving up on seq 2, got %v", delivered)
	}
}

func TestPeerSessionHandshakePingAndRetransmit(t *testing.T) {
	serverSID := [4]byte{0xC0, 0xA8, 0x01, 0x01}
	clientSID := [4]byte{0xC0, 0xA8, 0x01, 0x99}

	var mu sync.Mutex
	var sent [][]byte
	var payloads [][]byte
	readyCalled := false

	cfg := DefaultConfig("test", serverSID)
	cfg.DelayIdleUntilTracked = true
	cfg.PingInterval = 0 // manual ping test
	cfg.RetransmitInterval = 20 * time.Millisecond
	cfg.StaleTimeout = 5 * time.Second

	peer := NewPeerSession(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}, cfg, Callbacks{
		Send: func(pkt []byte) error {
			cp := make([]byte, len(pkt))
			copy(cp, pkt)
			mu.Lock()
			sent = append(sent, cp)
			mu.Unlock()
			return nil
		},
		OnReady: func() {
			mu.Lock()
			readyCalled = true
			mu.Unlock()
		},
		OnPayload: func(pkt []byte) {
			cp := make([]byte, len(pkt))
			copy(cp, pkt)
			mu.Lock()
			payloads = append(payloads, cp)
			mu.Unlock()
		},
	})
	defer func() {
		peer.Close("test done")
		peer.Wait()
	}()

	// 1. Are-you-there (0x03) -> expect I-am-here (0x04).
	peer.HandleDatagram(protocol.EncodeControlPacket(protocol.TypeAreYouThere, 0, clientSID, [4]byte{}))
	// 2. Are-you-ready (0x06) -> expect Ready (0x06).
	peer.HandleDatagram(protocol.EncodeControlPacket(protocol.TypeReady, 1, clientSID, serverSID))

	mu.Lock()
	if !readyCalled || len(sent) != 2 {
		t.Fatalf("handshake failed: ready=%v sent=%d", readyCalled, len(sent))
	}
	if binary.LittleEndian.Uint16(sent[0][4:6]) != protocol.TypeIAmHere || !bytes.Equal(sent[0][12:16], clientSID[:]) {
		t.Fatalf("bad pkt4: %x", sent[0])
	}
	if binary.LittleEndian.Uint16(sent[1][4:6]) != protocol.TypeReady {
		t.Fatalf("bad pkt6: %x", sent[1])
	}
	mu.Unlock()

	// 3. Ping request (0x07) -> expect reply with dir=0x01 & same counter.
	pingReq := protocol.PingPacket{
		Header:  protocol.Header{Seq: 7, SentID: clientSID, RcvdID: serverSID},
		Reply:   0x00,
		Counter: [4]byte{0x11, 0x22, 0x33, 0x44},
	}.Encode()
	peer.HandleDatagram(pingReq)

	mu.Lock()
	last := sent[len(sent)-1]
	mu.Unlock()
	pingResp, err := protocol.ParsePingPacket(last)
	if err != nil || pingResp.Reply != 0x01 || pingResp.Counter != [4]byte{0x11, 0x22, 0x33, 0x44} || pingResp.Header.Seq != 7 {
		t.Fatalf("bad ping reply: err=%v pkt=%+v", err, pingResp)
	}

	// 4. First tracked packet MUST have seq == 1 (critical for kappanhang Login reply).
	dummy := make([]byte, 32)
	binary.LittleEndian.PutUint32(dummy[0:4], 32)
	if err := peer.SendTracked(dummy); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	tracked := sent[len(sent)-1]
	mu.Unlock()
	if binary.LittleEndian.Uint16(tracked[6:8]) != 1 {
		t.Fatalf("first tracked seq=%d, want 1", binary.LittleEndian.Uint16(tracked[6:8]))
	}

	// 5. Client requests retransmit of seq=1 -> server resends twice.
	mu.Lock()
	beforeCount := len(sent)
	mu.Unlock()
	peer.HandleDatagram(protocol.EncodeRetransmitSingle(1, clientSID, serverSID))
	mu.Lock()
	afterCount := len(sent)
	retx1 := sent[beforeCount]
	retx2 := sent[beforeCount+1]
	mu.Unlock()
	if afterCount-beforeCount < 2 || !bytes.Equal(retx1, tracked) || !bytes.Equal(retx2, tracked) {
		t.Fatalf("retransmit mismatch: added=%d", afterCount-beforeCount)
	}
}

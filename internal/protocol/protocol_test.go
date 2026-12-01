package protocol

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
)

func TestEncodePasscode(t *testing.T) {
	// Verify deterministic mapping and ASCII wrap behavior (p > 126).
	got := EncodePasscode("icom")
	// 'i'(105)+0=105->0x37, 'c'(99)+1=100->0x50, 'o'(111)+2=113->0x53, 'm'(109)+3=112->0x28
	wantPrefix := []byte{0x37, 0x50, 0x53, 0x28}
	if !bytes.Equal(got[:4], wantPrefix) {
		t.Fatalf("EncodePasscode(\"icom\")[:4] = %x, want %x", got[:4], wantPrefix)
	}
	for i := 4; i < 16; i++ {
		if got[i] != 0 {
			t.Fatalf("expected zero padding at %d, got %x", i, got[i])
		}
	}

	// Wrap test: '~' = 126 at index 1 => p=127 => 32 + (127%127) = 32 => 0x47.
	wrap := EncodePasscode("~~")
	if wrap[0] != 0x52 || wrap[1] != 0x47 {
		t.Fatalf("wrap mismatch: got %x %x, want 52 47", wrap[0], wrap[1])
	}
}

func TestLoginReplyGoldenWire(t *testing.T) {
	// Golden capture from real IC-705 (kappanhang/controlstream.go):
	// 60 00 00 00 00 00 01 00 | e6 b2 7b 7b | bb 41 3f 2b |
	// 00 00 00 50 02 00 00 00 | 00 00 5d 37 12 82 3b de |
	// 00*32 | "FTTH\0..." (16B) | 01 00*15
	reply := LoginReply{
		Header: Header{
			Seq:    1,
			SentID: [4]byte{0xe6, 0xb2, 0x7b, 0x7b},
			RcvdID: [4]byte{0xbb, 0x41, 0x3f, 0x2b},
		},
		InnerSeq:       [2]byte{0x00, 0x00},
		TokRequest:     [2]byte{0x5d, 0x37},
		Token:          [4]byte{0x12, 0x82, 0x3b, 0xde},
		Allowed:        true,
		ConnectionType: "FTTH",
		FlagByte80:     0x01,
	}
	wire := reply.Encode()
	if len(wire) != LoginReplySize {
		t.Fatalf("len=%d want %d", len(wire), LoginReplySize)
	}

	wantHead := []byte{
		0x60, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00,
		0xe6, 0xb2, 0x7b, 0x7b, 0xbb, 0x41, 0x3f, 0x2b,
		0x00, 0x00, 0x00, 0x50, 0x02, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x5d, 0x37, 0x12, 0x82, 0x3b, 0xde,
	}
	if !bytes.Equal(wire[:32], wantHead) {
		t.Fatalf("head mismatch:\ngot:  %x\nwant: %x", wire[:32], wantHead)
	}
	if string(wire[0x40:0x44]) != "FTTH" || wire[0x50] != 0x01 {
		t.Fatalf("tail mismatch: conn=%q flag=%x", wire[0x40:0x44], wire[0x50])
	}

	// Denied login check.
	denied := reply
	denied.Allowed = false
	dw := denied.Encode()
	if !bytes.Equal(dw[0x30:0x34], []byte{0xFF, 0xFF, 0xFF, 0xFE}) {
		t.Fatalf("denied error bytes = %x, want fffffffe", dw[0x30:0x34])
	}
}

func TestCapabilitiesGoldenOffsets(t *testing.T) {
	mac := [6]byte{0x00, 0x90, 0xC7, 0x73, 0x00, 0x02}
	guid := MakeMACGUID(mac)

	capPkt := CapabilitiesPacket{
		Header: Header{
			Seq:    2,
			SentID: [4]byte{0x01, 0x13, 0x11, 0x18},
			RcvdID: [4]byte{0x38, 0xff, 0x55, 0x7d},
		},
		InnerSeq:   [2]byte{0x00, 0x07},
		TokRequest: [2]byte{0x7f, 0x91},
		Token:      [4]byte{0x00, 0x00, 0x4f, 0x0d},
		Radios: []RadioCapability{
			{
				GUID:     guid,
				Name:     "IC-7300MK2",
				Audio:    "ICOM_VAUDIO",
				ConnType: [2]byte{0x3F, 0x07},
				CIVAddr:  0xB6,
				RxSample: [2]byte{0x01, 0x8B},
				TxSample: [2]byte{0x01, 0x8B},
				EnableA:  0x01,
				EnableB:  0x01,
				EnableC:  0x01,
				BaudRate: 115200,
				CapF:     [2]byte{0x01, 0x50},
				CapG:     [2]byte{0x90, 0x01},
			},
		},
	}
	wire := capPkt.Encode()
	if len(wire) != CapabilitiesSingleSize {
		t.Fatalf("len=%d, want 168", len(wire))
	}
	if binary.LittleEndian.Uint32(wire[0:4]) != 0xA8 {
		t.Fatalf("len field = %x", wire[0:4])
	}
	if binary.BigEndian.Uint32(wire[0x10:0x14]) != 0x98 {
		t.Fatalf("payloadsize = %x", wire[0x10:0x14])
	}
	if wire[0x14] != 0x02 || wire[0x15] != 0x02 {
		t.Fatalf("reqreply/type = %x %x", wire[0x14], wire[0x15])
	}
	if binary.BigEndian.Uint16(wire[0x40:0x42]) != 1 {
		t.Fatalf("numradios = %x", wire[0x40:0x42])
	}
	// Check GUID/MAC at 0x42..0x52
	if wire[0x42+7] != 0x10 || wire[0x42+8] != 0x80 || !bytes.Equal(wire[0x42+10:0x42+16], mac[:]) {
		t.Fatalf("guid/mac = %x", wire[0x42:0x52])
	}
	// Check Name at 0x52, Audio at 0x72, CIV at 0x94, RxSample at 0x95..0x97, Baud at 0x9C..0xA0, CapF at 0xA0..0xA2
	if parseCString(wire[0x52:0x72]) != "IC-7300MK2" {
		t.Fatalf("name=%q", parseCString(wire[0x52:0x72]))
	}
	if parseCString(wire[0x72:0x92]) != "ICOM_VAUDIO" {
		t.Fatalf("audio=%q", parseCString(wire[0x72:0x92]))
	}
	if wire[0x94] != 0xB6 {
		t.Fatalf("civ=%x, want b6", wire[0x94])
	}
	if !bytes.Equal(wire[0x95:0x97], []byte{0x01, 0x8B}) {
		t.Fatalf("rxsample=%x", wire[0x95:0x97])
	}
	if binary.BigEndian.Uint32(wire[0x9C:0xA0]) != 115200 {
		t.Fatalf("baud=%d", binary.BigEndian.Uint32(wire[0x9C:0xA0]))
	}
	if !bytes.Equal(wire[0xA0:0xA2], []byte{0x01, 0x50}) {
		t.Fatalf("capf=%x", wire[0xA0:0xA2])
	}
}

func TestStatusAndConnInfoReplyOffsets(t *testing.T) {
	guid := MakeMACGUID([6]byte{0x00, 0x90, 0xC7, 0x0E, 0x86, 0x01})
	st := StatusPacket{
		Header:    Header{Seq: 3},
		GUID:      guid,
		CivPort:   50002,
		AudioPort: 50003,
	}
	sw := st.Encode()
	if len(sw) != StatusSize {
		t.Fatalf("status len=%d", len(sw))
	}
	if binary.BigEndian.Uint16(sw[0x42:0x44]) != 50002 || binary.BigEndian.Uint16(sw[0x46:0x48]) != 50003 {
		t.Fatalf("ports mismatch: civ=%d audio=%d", binary.BigEndian.Uint16(sw[0x42:0x44]), binary.BigEndian.Uint16(sw[0x46:0x48]))
	}

	ci := ConnInfoReply{
		Header:    Header{Seq: 4},
		GUID:      guid,
		Name:      "IC-7300MK2",
		Busy:      1,
		Computer:  "icom-pc",
		IPAddress: net.IPv4(192, 168, 3, 3),
	}
	cw := ci.Encode()
	if len(cw) != ConnInfoSize {
		t.Fatalf("conninfo len=%d", len(cw))
	}
	if cw[0x14] != 0x03 || cw[0x15] != 0x00 {
		t.Fatalf("reqreply/type = %x %x", cw[0x14], cw[0x15])
	}
	if binary.LittleEndian.Uint32(cw[0x60:0x64]) != 1 {
		t.Fatalf("busy=%d", binary.LittleEndian.Uint32(cw[0x60:0x64]))
	}
	if parseCString(cw[0x64:0x74]) != "icom-pc" {
		t.Fatalf("computer=%q", parseCString(cw[0x64:0x74]))
	}
	if !bytes.Equal(cw[0x84:0x88], []byte{192, 168, 3, 3}) {
		t.Fatalf("ip=%x", cw[0x84:0x88])
	}
}

func TestCivDataLargeSpectrumFrame(t *testing.T) {
	// 497-byte reassembled spectrum CI-V frame exceeds 255 bytes; datalen must be uint16 LE.
	frame := make([]byte, 497)
	frame[0], frame[1], frame[2], frame[3] = 0xFE, 0xFE, 0xE0, 0xB6
	frame[4], frame[5], frame[6] = 0x27, 0x00, 0x00
	frame[496] = 0xFD

	pkt := CivDataPacket{
		Header: Header{Seq: 12},
		CivSeq: 0x0102,
		Data:   frame,
	}
	wire := pkt.Encode()
	if len(wire) != 21+497 {
		t.Fatalf("len=%d, want 518", len(wire))
	}
	parsed, err := ParseCivDataPacket(wire)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if parsed.CivSeq != 0x0102 || !bytes.Equal(parsed.Data, frame) {
		t.Fatalf("roundtrip mismatch")
	}
}

func TestAudioSplitAndULawRoundtrip(t *testing.T) {
	// 48kHz S16LE mono 20ms = 1920 bytes => 1364 + 556 bytes.
	pcm := make([]byte, 1920)
	chunks := SplitAudioPayload(pcm)
	if len(chunks) != 2 || len(chunks[0]) != 1364 || len(chunks[1]) != 556 {
		t.Fatalf("unexpected chunks: %d", len(chunks))
	}
	p1 := AudioDataPacket{Header: Header{Seq: 1}, SendSeq: 10, Data: chunks[0]}.Encode()
	p2 := AudioDataPacket{Header: Header{Seq: 2}, SendSeq: 11, Data: chunks[1]}.Encode()
	if binary.LittleEndian.Uint32(p1[0:4]) != 0x056C || binary.LittleEndian.Uint32(p2[0:4]) != 0x0244 {
		t.Fatalf("unexpected audio packet lengths: p1=%x p2=%x", p1[0:4], p2[0:4])
	}
	if p1[0x10] != 0x80 || p1[0x11] != 0x00 {
		t.Fatalf("ident mismatch: %x %x", p1[0x10], p1[0x11])
	}

	// Verify G.711 u-Law encode/decode accuracy on a few representative amplitudes.
	samples := []int16{0, 500, -500, 4000, -4000, 16000, -16000, 30000, -30000}
	for _, s := range samples {
		u := EncodeULawSample(s)
		d := DecodeULawSample(u)
		diff := int(d) - int(s)
		if diff < 0 {
			diff = -diff
		}
		// G.711 quantization error is < 4% of amplitude + small bias.
		maxErr := int(float64(absInt(int(s)))*0.04) + 64
		if diff > maxErr {
			t.Fatalf("uLaw roundtrip s=%d -> u=%02x -> d=%d (diff=%d > %d)", s, u, d, diff, maxErr)
		}
	}
}

func TestRetransmitRangeParsing(t *testing.T) {
	sid := [4]byte{1, 2, 3, 4}
	rid := [4]byte{5, 6, 7, 8}

	single := EncodeRetransmitSingle(42, sid, rid)
	r1, err := ParseRetransmitRanges(single)
	if err != nil || len(r1) != 1 || r1[0].Start != 42 || r1[0].End != 42 {
		t.Fatalf("single parse failed: %v %+v", err, r1)
	}

	multi := EncodeRetransmitRanges([]SeqRange{{Start: 10, End: 12}, {Start: 65535, End: 1}}, sid, rid)
	r2, err := ParseRetransmitRanges(multi)
	if err != nil || len(r2) != 2 || r2[0] != (SeqRange{10, 12}) || r2[1] != (SeqRange{65535, 1}) {
		t.Fatalf("multi parse failed: %v %+v", err, r2)
	}
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

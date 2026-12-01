package protocol

import (
	"encoding/binary"
	"errors"
	"net"
)

// Packet size constants (wire lengths in bytes).
const (
	ControlSize            = 0x10 // 16
	PingSize               = 0x15 // 21
	OpenCloseSize          = 0x16 // 22
	RetransmitRangeMinSize = 0x14 // 20 (16B header + at least one 4B range pair; standard is 0x18 = 24)
	TokenSize              = 0x40 // 64
	StatusSize             = 0x50 // 80
	LoginReplySize         = 0x60 // 96
	LoginSize              = 0x80 // 128
	ConnInfoSize           = 0x90 // 144
	CapabilitiesHeaderSize = 0x42 // 66
	RadioCapSize           = 0x66 // 102
	CapabilitiesSingleSize = 0xA8 // 168 (0x42 + 0x66)
	CivHeaderSize          = 0x15 // 21
	AudioHeaderSize        = 0x18 // 24
)

// Common header type values (offset 0x04, uint16 LE).
const (
	TypeDataIdle    uint16 = 0x0000
	TypeRetransmit  uint16 = 0x0001
	TypeAreYouThere uint16 = 0x0003
	TypeIAmHere     uint16 = 0x0004
	TypeDisconnect  uint16 = 0x0005
	TypeReady       uint16 = 0x0006
	TypePing        uint16 = 0x0007
)

var (
	ErrShortPacket = errors.New("packet too short")
	ErrBadLength   = errors.New("packet length mismatch")
)

// Header represents the common 16-byte Icom UDP transport header.
// SentID and RcvdID are stored as opaque 4-byte wire slices so any client endianness is echoed verbatim.
type Header struct {
	Len    uint32
	Type   uint16
	Seq    uint16
	SentID [4]byte
	RcvdID [4]byte
}

func MakeSID(ip net.IP, port uint16) [4]byte {
	var sid [4]byte
	v4 := ip.To4()
	if v4 != nil {
		sid[0] = v4[2]
		sid[1] = v4[3]
	} else {
		sid[0] = 0x7F
		sid[1] = 0x01
	}
	binary.BigEndian.PutUint16(sid[2:4], port)
	return sid
}

func ParseHeader(b []byte) (Header, error) {
	if len(b) < ControlSize {
		return Header{}, ErrShortPacket
	}
	var h Header
	h.Len = binary.LittleEndian.Uint32(b[0:4])
	h.Type = binary.LittleEndian.Uint16(b[4:6])
	h.Seq = binary.LittleEndian.Uint16(b[6:8])
	copy(h.SentID[:], b[8:12])
	copy(h.RcvdID[:], b[12:16])
	return h, nil
}

func (h Header) WriteTo(b []byte) {
	binary.LittleEndian.PutUint32(b[0:4], h.Len)
	binary.LittleEndian.PutUint16(b[4:6], h.Type)
	binary.LittleEndian.PutUint16(b[6:8], h.Seq)
	copy(b[8:12], h.SentID[:])
	copy(b[12:16], h.RcvdID[:])
}

func EncodeControlPacket(pktType uint16, seq uint16, sentID, rcvdID [4]byte) []byte {
	b := make([]byte, ControlSize)
	Header{
		Len:    ControlSize,
		Type:   pktType,
		Seq:    seq,
		SentID: sentID,
		RcvdID: rcvdID,
	}.WriteTo(b)
	return b
}

// PingPacket is the 21-byte keepalive/RTT packet (type 0x0007).
type PingPacket struct {
	Header  Header
	Reply   byte    // 0x00 = request, 0x01 = reply
	Counter [4]byte // echoed verbatim on reply
}

func IsPingPacket(b []byte) bool {
	if len(b) != PingSize {
		return false
	}
	// First byte may be 0x15 or 0x00 on real radios.
	return b[1] == 0x00 && b[2] == 0x00 && b[3] == 0x00 && b[4] == 0x07 && b[5] == 0x00
}

func ParsePingPacket(b []byte) (PingPacket, error) {
	if !IsPingPacket(b) {
		return PingPacket{}, ErrBadLength
	}
	h, err := ParseHeader(b)
	if err != nil {
		return PingPacket{}, err
	}
	var p PingPacket
	p.Header = h
	p.Reply = b[16]
	copy(p.Counter[:], b[17:21])
	return p, nil
}

func (p PingPacket) Encode() []byte {
	b := make([]byte, PingSize)
	h := p.Header
	if h.Len == 0 {
		h.Len = PingSize
	}
	h.Type = TypePing
	h.WriteTo(b)
	b[16] = p.Reply
	copy(b[17:21], p.Counter[:])
	return b
}

// SeqRange represents an inclusive retransmit request range [Start, End].
type SeqRange struct {
	Start uint16
	End   uint16
}

// ParseRetransmitRanges extracts requested sequence ranges from a type=0x0001 packet.
// Compatible with both 16B single-packet requests and >=20B multi/range requests (kappanhang & wfview).
func ParseRetransmitRanges(b []byte) ([]SeqRange, error) {
	h, err := ParseHeader(b)
	if err != nil {
		return nil, err
	}
	if h.Type != TypeRetransmit {
		return nil, errors.New("not a retransmit packet")
	}
	if len(b) == ControlSize {
		return []SeqRange{{Start: h.Seq, End: h.Seq}}, nil
	}
	payload := b[ControlSize:]
	var ranges []SeqRange
	for len(payload) >= 4 {
		start := binary.LittleEndian.Uint16(payload[0:2])
		end := binary.LittleEndian.Uint16(payload[2:4])
		ranges = append(ranges, SeqRange{Start: start, End: end})
		payload = payload[4:]
	}
	// Handle odd trailing 2-byte single seq if any client sends non-paired list.
	if len(payload) == 2 {
		seq := binary.LittleEndian.Uint16(payload[0:2])
		ranges = append(ranges, SeqRange{Start: seq, End: seq})
	}
	return ranges, nil
}

// EncodeRetransmitSingle encodes a 16-byte single-packet retransmit request.
func EncodeRetransmitSingle(seq uint16, sentID, rcvdID [4]byte) []byte {
	return EncodeControlPacket(TypeRetransmit, seq, sentID, rcvdID)
}

// EncodeRetransmitRanges encodes a multi/range retransmit request (16B header + 4B per range).
func EncodeRetransmitRanges(ranges []SeqRange, sentID, rcvdID [4]byte) []byte {
	totalLen := ControlSize + len(ranges)*4
	b := make([]byte, totalLen)
	Header{
		Len:    uint32(totalLen),
		Type:   TypeRetransmit,
		Seq:    0,
		SentID: sentID,
		RcvdID: rcvdID,
	}.WriteTo(b)
	for i, r := range ranges {
		off := ControlSize + i*4
		binary.LittleEndian.PutUint16(b[off:off+2], r.Start)
		binary.LittleEndian.PutUint16(b[off+2:off+4], r.End)
	}
	return b
}

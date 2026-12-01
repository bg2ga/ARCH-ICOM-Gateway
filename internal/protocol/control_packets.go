package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
)

// Control request/reply constants.
const (
	ReqReplyRequest byte = 0x01
	ReqReplyReply   byte = 0x02
	ReqReplyNotify  byte = 0x03

	TokenTypeDeauth           byte = 0x01
	TokenTypeCreate           byte = 0x02
	TokenTypeStreamReq        byte = 0x03
	TokenTypeStreamDisconnect byte = 0x04
	TokenTypeRenew            byte = 0x05
)

// Error codes (wire bytes, matching LE uint32 0xFEFFFFFF / 0xFFFFFFFF).
var (
	LoginErrorInvalidCreds = [4]byte{0xFF, 0xFF, 0xFF, 0xFE}
	ErrorRejected          = [4]byte{0xFF, 0xFF, 0xFF, 0xFF}
	ErrorOK                = [4]byte{0x00, 0x00, 0x00, 0x00}
)

// MakeMACGUID builds the 16-byte Ethernet radio identifier:
// [0..6]=0, [7..8]=0x10 0x80 (commoncap 0x8010 LE), [9]=0, [10..15]=MAC.
func MakeMACGUID(mac [6]byte) [16]byte {
	var guid [16]byte
	guid[7] = 0x10
	guid[8] = 0x80
	copy(guid[10:16], mac[:])
	return guid
}

func parseCString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		return string(b[:idx])
	}
	return string(b)
}

func writeCString(dst []byte, s string) {
	n := len(s)
	if n > len(dst) {
		n = len(dst)
	}
	copy(dst[:n], s[:n])
}

// LoginRequest (0x80, 128B) sent by client on UDP 50001.
type LoginRequest struct {
	Header     Header
	InnerSeq   [2]byte
	TokRequest [2]byte
	Username   [16]byte
	Password   [16]byte
	ClientName string
}

func ParseLoginRequest(b []byte) (LoginRequest, error) {
	if len(b) != LoginSize {
		return LoginRequest{}, ErrBadLength
	}
	h, err := ParseHeader(b)
	if err != nil {
		return LoginRequest{}, err
	}
	var req LoginRequest
	req.Header = h
	copy(req.InnerSeq[:], b[0x16:0x18])
	copy(req.TokRequest[:], b[0x1A:0x1C])
	copy(req.Username[:], b[0x40:0x50])
	copy(req.Password[:], b[0x50:0x60])
	req.ClientName = parseCString(b[0x60:0x70])
	return req, nil
}

// LoginReply (0x60, 96B) sent by server on UDP 50001.
type LoginReply struct {
	Header         Header
	InnerSeq       [2]byte
	TokRequest     [2]byte
	Token          [4]byte
	Allowed        bool
	ConnectionType string // e.g. "FTTH"
	FlagByte80     byte   // 0x01 on real IC-705 captures when allowed
}

func (r LoginReply) Encode() []byte {
	b := make([]byte, LoginReplySize)
	h := r.Header
	h.Len = LoginReplySize
	h.Type = TypeDataIdle
	h.WriteTo(b)

	binary.BigEndian.PutUint32(b[0x10:0x14], LoginReplySize-ControlSize) // 0x50
	b[0x14] = ReqReplyReply                                              // 0x02 (real radio)
	b[0x15] = 0x00
	copy(b[0x16:0x18], r.InnerSeq[:])
	copy(b[0x1A:0x1C], r.TokRequest[:])
	copy(b[0x1C:0x20], r.Token[:])

	if !r.Allowed {
		copy(b[0x30:0x34], LoginErrorInvalidCreds[:])
	} else {
		conn := r.ConnectionType
		if conn == "" {
			conn = "FTTH"
		}
		writeCString(b[0x40:0x50], conn)
		b[0x50] = r.FlagByte80
	}
	return b
}

// TokenPacket (0x40, 64B) used for token create/renew/disconnect/deauth on UDP 50001.
type TokenPacket struct {
	Header       Header
	RequestReply byte
	RequestType  byte
	InnerSeq     [2]byte
	TokRequest   [2]byte
	Token        [4]byte
	GUID         [16]byte
	Response     [4]byte
}

func ParseTokenPacket(b []byte) (TokenPacket, error) {
	if len(b) != TokenSize {
		return TokenPacket{}, ErrBadLength
	}
	h, err := ParseHeader(b)
	if err != nil {
		return TokenPacket{}, err
	}
	var p TokenPacket
	p.Header = h
	p.RequestReply = b[0x14]
	p.RequestType = b[0x15]
	copy(p.InnerSeq[:], b[0x16:0x18])
	copy(p.TokRequest[:], b[0x1A:0x1C])
	copy(p.Token[:], b[0x1C:0x20])
	copy(p.GUID[:], b[0x20:0x30])
	copy(p.Response[:], b[0x30:0x34])
	return p, nil
}

func (p TokenPacket) Encode() []byte {
	b := make([]byte, TokenSize)
	h := p.Header
	h.Len = TokenSize
	h.Type = TypeDataIdle
	h.WriteTo(b)

	binary.BigEndian.PutUint32(b[0x10:0x14], TokenSize-ControlSize) // 0x30
	b[0x14] = p.RequestReply
	b[0x15] = p.RequestType
	copy(b[0x16:0x18], p.InnerSeq[:])
	copy(b[0x1A:0x1C], p.TokRequest[:])
	copy(b[0x1C:0x20], p.Token[:])
	copy(b[0x20:0x30], p.GUID[:])
	copy(b[0x30:0x34], p.Response[:])
	return b
}

// RadioCapability represents one 102-byte (0x66) radio block inside Capabilities (0xa8).
type RadioCapability struct {
	GUID     [16]byte
	Name     string  // up to 32B, e.g. "IC-7300MK2"
	Audio    string  // up to 32B, "ICOM_VAUDIO"
	ConnType [2]byte // wire bytes: {0x3F, 0x07} Ethernet, {0x07, 0x07} Wi-Fi
	CIVAddr  byte    // e.g. 0xB6 for IC-7300MK2
	RxSample [2]byte // wire bytes: {0x01, 0x8B} or {0x01, 0xFF}
	TxSample [2]byte // wire bytes: {0x01, 0x8B} or {0x00, 0x00} when TX disabled
	EnableA  byte    // 0x01
	EnableB  byte    // 0x01
	EnableC  byte    // 0x01
	BaudRate uint32  // e.g. 115200 (encoded BE)
	CapF     [2]byte // wire bytes: {0x01, 0x50}
	CapG     [2]byte // wire bytes: {0x90, 0x01}
}

// CapabilitiesPacket (0xA8, 168B for 1 radio) sent by server on UDP 50001.
type CapabilitiesPacket struct {
	Header     Header
	InnerSeq   [2]byte
	TokRequest [2]byte
	Token      [4]byte
	Radios     []RadioCapability
}

func (p CapabilitiesPacket) Encode() []byte {
	totalLen := CapabilitiesHeaderSize + len(p.Radios)*RadioCapSize
	b := make([]byte, totalLen)
	h := p.Header
	h.Len = uint32(totalLen)
	h.Type = TypeDataIdle
	h.WriteTo(b)

	binary.BigEndian.PutUint32(b[0x10:0x14], uint32(totalLen-ControlSize)) // 0x98 for 1 radio
	b[0x14] = ReqReplyReply                                                // 0x02
	b[0x15] = TokenTypeCreate                                              // 0x02
	copy(b[0x16:0x18], p.InnerSeq[:])
	copy(b[0x1A:0x1C], p.TokRequest[:])
	copy(b[0x1C:0x20], p.Token[:])
	binary.BigEndian.PutUint16(b[0x40:0x42], uint16(len(p.Radios)))

	for i, r := range p.Radios {
		off := CapabilitiesHeaderSize + i*RadioCapSize
		rb := b[off : off+RadioCapSize]
		copy(rb[0x00:0x10], r.GUID[:])
		writeCString(rb[0x10:0x30], r.Name)
		audioName := r.Audio
		if audioName == "" {
			audioName = "ICOM_VAUDIO"
		}
		writeCString(rb[0x30:0x50], audioName)
		copy(rb[0x50:0x52], r.ConnType[:])
		rb[0x52] = r.CIVAddr
		copy(rb[0x53:0x55], r.RxSample[:])
		copy(rb[0x55:0x57], r.TxSample[:])
		rb[0x57] = r.EnableA
		rb[0x58] = r.EnableB
		rb[0x59] = r.EnableC
		binary.BigEndian.PutUint32(rb[0x5A:0x5E], r.BaudRate)
		copy(rb[0x5E:0x60], r.CapF[:])
		rb[0x60] = 0x00
		copy(rb[0x61:0x63], r.CapG[:])
	}
	return b
}

// StatusPacket (0x50, 80B) sent by server in response to ConnInfo stream request (or radio disconnect).
type StatusPacket struct {
	Header       Header
	InnerSeq     [2]byte
	TokRequest   [2]byte
	Token        [4]byte
	GUID         [16]byte
	Error        [4]byte
	Disconnected bool
	CivPort      uint16
	AudioPort    uint16
}

func (p StatusPacket) Encode() []byte {
	b := make([]byte, StatusSize)
	h := p.Header
	h.Len = StatusSize
	h.Type = TypeDataIdle
	h.WriteTo(b)

	binary.BigEndian.PutUint32(b[0x10:0x14], StatusSize-ControlSize) // 0x40
	b[0x14] = ReqReplyReply                                          // 0x02
	b[0x15] = TokenTypeStreamReq                                     // 0x03
	copy(b[0x16:0x18], p.InnerSeq[:])
	copy(b[0x1A:0x1C], p.TokRequest[:])
	copy(b[0x1C:0x20], p.Token[:])
	copy(b[0x20:0x30], p.GUID[:])
	copy(b[0x30:0x34], p.Error[:])
	if p.Disconnected {
		b[0x40] = 0x01
	}
	binary.BigEndian.PutUint16(b[0x42:0x44], p.CivPort)
	binary.BigEndian.PutUint16(b[0x46:0x48], p.AudioPort)
	return b
}

// ConnInfoRequest (0x90, 144B) sent by client to request serial/audio streams.
type ConnInfoRequest struct {
	Header     Header
	InnerSeq   [2]byte
	TokRequest [2]byte
	Token      [4]byte
	GUID       [16]byte
	Name       string
	Username   [16]byte
	RxEnable   byte
	TxEnable   byte
	RxCodec    byte
	TxCodec    byte
	RxSample   uint32
	TxSample   uint32
	CivPort    uint32
	AudioPort  uint32
	TxBufferMs uint32
	Convert    byte
}

func ParseConnInfoRequest(b []byte) (ConnInfoRequest, error) {
	if len(b) != ConnInfoSize {
		return ConnInfoRequest{}, ErrBadLength
	}
	h, err := ParseHeader(b)
	if err != nil {
		return ConnInfoRequest{}, err
	}
	if b[0x14] != ReqReplyRequest || b[0x15] != TokenTypeStreamReq {
		return ConnInfoRequest{}, errors.New("not a client conninfo stream request")
	}
	var req ConnInfoRequest
	req.Header = h
	copy(req.InnerSeq[:], b[0x16:0x18])
	copy(req.TokRequest[:], b[0x1A:0x1C])
	copy(req.Token[:], b[0x1C:0x20])
	copy(req.GUID[:], b[0x20:0x30])
	req.Name = parseCString(b[0x40:0x60])
	copy(req.Username[:], b[0x60:0x70])
	req.RxEnable = b[0x70]
	req.TxEnable = b[0x71]
	req.RxCodec = b[0x72]
	req.TxCodec = b[0x73]
	req.RxSample = binary.BigEndian.Uint32(b[0x74:0x78])
	req.TxSample = binary.BigEndian.Uint32(b[0x78:0x7C])
	req.CivPort = binary.BigEndian.Uint32(b[0x7C:0x80])
	req.AudioPort = binary.BigEndian.Uint32(b[0x80:0x84])
	req.TxBufferMs = binary.BigEndian.Uint32(b[0x84:0x88])
	req.Convert = b[0x88]
	return req, nil
}

// ConnInfoReply (0x90, 144B) sent by server to report radio availability/usage.
type ConnInfoReply struct {
	Header     Header
	TokRequest [2]byte
	Token      [4]byte
	GUID       [16]byte
	Name       string
	Busy       uint32 // 0 = idle, 1 = streaming/busy, 2 = radio unavailable
	Computer   string
	IPAddress  net.IP // IPv4 encoded as 4 bytes at offset 0x84
}

func (p ConnInfoReply) Encode() []byte {
	b := make([]byte, ConnInfoSize)
	h := p.Header
	h.Len = ConnInfoSize
	h.Type = TypeDataIdle
	h.WriteTo(b)

	binary.BigEndian.PutUint32(b[0x10:0x14], ConnInfoSize-ControlSize) // 0x80
	b[0x14] = ReqReplyNotify                                           // 0x03
	b[0x15] = 0x00
	copy(b[0x1A:0x1C], p.TokRequest[:])
	copy(b[0x1C:0x20], p.Token[:])
	copy(b[0x20:0x30], p.GUID[:])
	writeCString(b[0x40:0x60], p.Name)
	binary.LittleEndian.PutUint32(b[0x60:0x64], p.Busy)
	if p.Busy == 1 {
		writeCString(b[0x64:0x74], p.Computer)
		if v4 := p.IPAddress.To4(); v4 != nil {
			copy(b[0x84:0x88], v4)
		}
	}
	return b
}

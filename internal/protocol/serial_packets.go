package protocol

import (
	"encoding/binary"
	"errors"
)

const (
	SerialMarkerOpenClose byte = 0xC0
	SerialMarkerCIVData   byte = 0xC1
)

// OpenClosePacket (0x16, 22B) sent on UDP 50002 to open or close the CI-V data stream.
type OpenClosePacket struct {
	Header Header
	CivSeq uint16
	Magic  byte // 0x04 (wfview) or 0x05 (kappanhang) = open; 0x00 = close
}

func (p OpenClosePacket) IsOpen() bool {
	return p.Magic != 0x00
}

func ParseOpenClosePacket(b []byte) (OpenClosePacket, error) {
	if len(b) != OpenCloseSize {
		return OpenClosePacket{}, ErrBadLength
	}
	h, err := ParseHeader(b)
	if err != nil {
		return OpenClosePacket{}, err
	}
	if b[0x10] != SerialMarkerOpenClose {
		return OpenClosePacket{}, errors.New("invalid open/close marker")
	}
	return OpenClosePacket{
		Header: h,
		CivSeq: binary.BigEndian.Uint16(b[0x13:0x15]),
		Magic:  b[0x15],
	}, nil
}

func (p OpenClosePacket) Encode() []byte {
	b := make([]byte, OpenCloseSize)
	h := p.Header
	h.Len = OpenCloseSize
	h.Type = TypeDataIdle
	h.WriteTo(b)

	b[0x10] = SerialMarkerOpenClose
	b[0x11] = 0x01
	b[0x12] = 0x00
	binary.BigEndian.PutUint16(b[0x13:0x15], p.CivSeq)
	b[0x15] = p.Magic
	return b
}

// CivDataPacket (21 + N bytes) carries a raw CI-V frame on UDP 50002.
// DataLen at [0x11:0x13] is uint16 LE so reassembled 497-byte spectrum frames (>255B) encode cleanly.
type CivDataPacket struct {
	Header Header
	CivSeq uint16
	Data   []byte
}

func ParseCivDataPacket(b []byte) (CivDataPacket, error) {
	if len(b) <= CivHeaderSize {
		return CivDataPacket{}, ErrShortPacket
	}
	h, err := ParseHeader(b)
	if err != nil {
		return CivDataPacket{}, err
	}
	if b[0x10] != SerialMarkerCIVData {
		return CivDataPacket{}, errors.New("invalid civ data marker")
	}
	dataLen := int(binary.LittleEndian.Uint16(b[0x11:0x13]))
	if CivHeaderSize+dataLen != len(b) || int(h.Len) != len(b) {
		return CivDataPacket{}, ErrBadLength
	}
	data := make([]byte, dataLen)
	copy(data, b[CivHeaderSize:])
	return CivDataPacket{
		Header: h,
		CivSeq: binary.BigEndian.Uint16(b[0x13:0x15]),
		Data:   data,
	}, nil
}

func (p CivDataPacket) Encode() []byte {
	totalLen := CivHeaderSize + len(p.Data)
	b := make([]byte, totalLen)
	h := p.Header
	h.Len = uint32(totalLen)
	h.Type = TypeDataIdle
	h.WriteTo(b)

	b[0x10] = SerialMarkerCIVData
	binary.LittleEndian.PutUint16(b[0x11:0x13], uint16(len(p.Data)))
	binary.BigEndian.PutUint16(b[0x13:0x15], p.CivSeq)
	copy(b[CivHeaderSize:], p.Data)
	return b
}

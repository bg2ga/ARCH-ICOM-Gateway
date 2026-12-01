package protocol

import (
	"encoding/binary"
	"errors"
)

const (
	MaxAudioPayload = 1364 // 0x0554 bytes per UDP audio datagram

	AudioIdentDefault uint16 = 0x0080 // wire bytes: 0x80, 0x00
)

// Standard Icom LAN audio codec identifiers (negotiated in ConnInfo 0x90).
const (
	CodecULaw1Ch   byte = 0x01 // G.711 u-Law, 8-bit, 1ch
	CodecPCM8_1Ch  byte = 0x02 // U8 PCM, 8-bit, 1ch
	CodecPCM16_1Ch byte = 0x04 // S16LE PCM, 16-bit, 1ch (default)
	CodecPCM8_2Ch  byte = 0x08 // U8 PCM, 8-bit, 2ch
	CodecPCM16_2Ch byte = 0x10 // S16LE PCM, 16-bit, 2ch
	CodecULaw2Ch   byte = 0x20 // G.711 u-Law, 8-bit, 2ch
)

type CodecInfo struct {
	Channels       int
	BytesPerSample int
	IsULaw         bool
	IsPCM8         bool
	IsPCM16        bool
}

func ParseCodec(codec byte) (CodecInfo, error) {
	switch codec {
	case CodecULaw1Ch:
		return CodecInfo{Channels: 1, BytesPerSample: 1, IsULaw: true}, nil
	case CodecPCM8_1Ch:
		return CodecInfo{Channels: 1, BytesPerSample: 1, IsPCM8: true}, nil
	case CodecPCM16_1Ch:
		return CodecInfo{Channels: 1, BytesPerSample: 2, IsPCM16: true}, nil
	case CodecPCM8_2Ch:
		return CodecInfo{Channels: 2, BytesPerSample: 1, IsPCM8: true}, nil
	case CodecPCM16_2Ch:
		return CodecInfo{Channels: 2, BytesPerSample: 2, IsPCM16: true}, nil
	case CodecULaw2Ch:
		return CodecInfo{Channels: 2, BytesPerSample: 1, IsULaw: true}, nil
	default:
		return CodecInfo{}, errors.New("unsupported audio codec")
	}
}

// AudioDataPacket (24 + N bytes) carries one audio datagram on UDP 50003.
type AudioDataPacket struct {
	Header  Header
	Ident   uint16 // LE on wire: 0x0080 -> 80 00
	SendSeq uint16 // BE on wire
	Data    []byte
}

func ParseAudioDataPacket(b []byte) (AudioDataPacket, error) {
	if len(b) <= AudioHeaderSize {
		return AudioDataPacket{}, ErrShortPacket
	}
	h, err := ParseHeader(b)
	if err != nil {
		return AudioDataPacket{}, err
	}
	dataLen := int(binary.BigEndian.Uint16(b[0x16:0x18]))
	if AudioHeaderSize+dataLen != len(b) {
		return AudioDataPacket{}, ErrBadLength
	}
	data := make([]byte, dataLen)
	copy(data, b[AudioHeaderSize:])
	return AudioDataPacket{
		Header:  h,
		Ident:   binary.LittleEndian.Uint16(b[0x10:0x12]),
		SendSeq: binary.BigEndian.Uint16(b[0x12:0x14]),
		Data:    data,
	}, nil
}

func (p AudioDataPacket) Encode() []byte {
	totalLen := AudioHeaderSize + len(p.Data)
	b := make([]byte, totalLen)
	h := p.Header
	h.Len = uint32(totalLen)
	h.Type = TypeDataIdle
	h.WriteTo(b)

	ident := p.Ident
	if ident == 0 {
		ident = AudioIdentDefault
	}
	binary.LittleEndian.PutUint16(b[0x10:0x12], ident)
	binary.BigEndian.PutUint16(b[0x12:0x14], p.SendSeq)
	b[0x14] = 0x00
	b[0x15] = 0x00
	binary.BigEndian.PutUint16(b[0x16:0x18], uint16(len(p.Data)))
	copy(b[AudioHeaderSize:], p.Data)
	return b
}

// SplitAudioPayload splits an encoded audio frame into <=1364-byte UDP chunks.
func SplitAudioPayload(payload []byte) [][]byte {
	if len(payload) == 0 {
		return nil
	}
	var chunks [][]byte
	for off := 0; off < len(payload); off += MaxAudioPayload {
		end := off + MaxAudioPayload
		if end > len(payload) {
			end = len(payload)
		}
		chunk := make([]byte, end-off)
		copy(chunk, payload[off:end])
		chunks = append(chunks, chunk)
	}
	return chunks
}

// ITU-T G.711 u-Law encoding/decoding (bit-inverted wire representation).
var ulawSegEnd = [8]int{0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF, 0x1FFF, 0x3FFF, 0x7FFF}

func EncodeULawSample(s int16) byte {
	const (
		bias = 0x84
		clip = 32635
	)
	pcm := int(s)
	var mask byte
	if pcm < 0 {
		pcm = bias - pcm
		mask = 0x7F
	} else {
		pcm = bias + pcm
		mask = 0xFF
	}
	if pcm > bias+clip {
		pcm = bias + clip
	}
	seg := 0
	for seg < 8 && pcm > ulawSegEnd[seg] {
		seg++
	}
	if seg > 7 {
		seg = 7
	}
	mant := (pcm >> (seg + 3)) & 0x0F
	return byte((seg<<4)|mant) ^ mask
}

func DecodeULawSample(u byte) int16 {
	u = ^u
	sign := 1
	if (u & 0x80) != 0 {
		sign = -1
	}
	exp := int((u >> 4) & 0x07)
	mant := int(u & 0x0F)
	t := ((mant << 3) + 0x84) << exp
	s := (t - 0x84) * sign
	if s > 32767 {
		s = 32767
	} else if s < -32768 {
		s = -32768
	}
	return int16(s)
}

// EncodeFromS16LE converts S16LE PCM samples (with the target channel count) into the negotiated Icom codec bytes.
func EncodeFromS16LE(codec byte, s16le []byte) ([]byte, error) {
	info, err := ParseCodec(codec)
	if err != nil {
		return nil, err
	}
	if info.IsPCM16 {
		out := make([]byte, len(s16le))
		copy(out, s16le)
		return out, nil
	}
	nSamples := len(s16le) / 2
	out := make([]byte, nSamples)
	for i := 0; i < nSamples; i++ {
		s := int16(binary.LittleEndian.Uint16(s16le[i*2 : i*2+2]))
		if info.IsULaw {
			out[i] = EncodeULawSample(s)
		} else {
			// S16LE -> U8 [0..255]
			out[i] = byte((int(s) >> 8) + 128)
		}
	}
	return out, nil
}

// DecodeToS16LE converts negotiated Icom codec bytes into S16LE PCM samples (preserving channel count).
func DecodeToS16LE(codec byte, wire []byte) ([]byte, error) {
	info, err := ParseCodec(codec)
	if err != nil {
		return nil, err
	}
	if info.IsPCM16 {
		out := make([]byte, len(wire))
		copy(out, wire)
		return out, nil
	}
	out := make([]byte, len(wire)*2)
	for i, b := range wire {
		var s int16
		if info.IsULaw {
			s = DecodeULawSample(b)
		} else {
			// U8 [0..255] -> S16LE
			s = int16((int(b) - 128) << 8)
		}
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out, nil
}

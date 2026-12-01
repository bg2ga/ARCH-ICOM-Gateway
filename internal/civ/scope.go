package civ

import "ic7300-lan-bridge/internal/config"

// ScopeProcessor either passes 0x27 0x00 11-fragment waterfall frames through verbatim
// or reassembles them into a single 497-byte LAN spectrum frame (seq 01/01).
type ScopeProcessor struct {
	mode string

	active   bool
	toAddr   byte
	fromAddr byte
	sel      byte
	nextSeq  int
	header   []byte
	pixels   []byte
}

func NewScopeProcessor(mode string) *ScopeProcessor {
	if mode != config.SpectrumReassemble {
		mode = config.SpectrumPassthrough
	}
	return &ScopeProcessor{
		mode:   mode,
		pixels: make([]byte, 0, 475),
	}
}

func (p *ScopeProcessor) Mode() string { return p.mode }

func (p *ScopeProcessor) Reset() {
	p.active = false
	p.nextSeq = 0
	p.header = p.header[:0]
	p.pixels = p.pixels[:0]
}

func decodeBCDByte(b byte) (int, bool) {
	hi := int(b >> 4)
	lo := int(b & 0x0F)
	if hi > 9 || lo > 9 {
		return 0, false
	}
	return hi*10 + lo, true
}

// Process handles a single complete CI-V frame from the radio.
// Returns 0 frames while accumulating fragments, or 1 frame when ready to emit.
func (p *ScopeProcessor) Process(frame []byte) [][]byte {
	if p.mode != config.SpectrumReassemble {
		return [][]byte{frame}
	}
	// Check for FE FE <to> <from> 27 00 <sel> <seqBCD> <maxBCD> ... FD
	if len(frame) < 10 || frame[0] != 0xFE || frame[1] != 0xFE ||
		frame[4] != 0x27 || frame[5] != 0x00 || frame[len(frame)-1] != 0xFD {
		return [][]byte{frame}
	}

	seq, ok1 := decodeBCDByte(frame[7])
	total, ok2 := decodeBCDByte(frame[8])
	if !ok1 || !ok2 {
		return [][]byte{frame}
	}
	// Already a single-packet LAN spectrum frame.
	if total == 1 {
		return [][]byte{frame}
	}
	// Only reassemble 11-division IC-7300/7300MK2/705/9700 frames.
	if total != 11 {
		return [][]byte{frame}
	}

	payload := frame[9 : len(frame)-1]
	if seq == 1 {
		p.Reset()
		// Out-of-range flag (last byte of 12-byte header == 0x01) has no following pixel divisions.
		if len(payload) > 0 && payload[len(payload)-1] == 0x01 {
			return [][]byte{frame}
		}
		p.active = true
		p.toAddr = frame[2]
		p.fromAddr = frame[3]
		p.sel = frame[6]
		p.header = append(p.header[:0], payload...)
		p.pixels = p.pixels[:0]
		p.nextSeq = 2
		return nil
	}

	if !p.active || seq != p.nextSeq {
		p.Reset()
		return nil
	}

	p.pixels = append(p.pixels, payload...)
	p.nextSeq++

	if seq == total {
		// Emit single combined frame: FE FE <to> <from> 27 00 <sel> 01 01 <header> <pixels> FD
		out := make([]byte, 0, 9+len(p.header)+len(p.pixels)+1)
		out = append(out, 0xFE, 0xFE, p.toAddr, p.fromAddr, 0x27, 0x00, p.sel, 0x01, 0x01)
		out = append(out, p.header...)
		out = append(out, p.pixels...)
		out = append(out, 0xFD)
		p.Reset()
		return [][]byte{out}
	}
	return nil
}

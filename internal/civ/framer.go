package civ

const maxCIVFrameLen = 1024

// Framer extracts complete CI-V frames (FE FE ... FD) from an arbitrary byte stream.
type Framer struct {
	buf       []byte
	inFrame   bool
	seenOneFE bool
}

func NewFramer() *Framer {
	return &Framer{
		buf: make([]byte, 0, 128),
	}
}

// Feed consumes raw bytes from a serial stream and returns zero or more complete CI-V frames.
func (f *Framer) Feed(data []byte) [][]byte {
	var frames [][]byte
	for _, b := range data {
		if !f.inFrame {
			if b == 0xFE {
				if f.seenOneFE {
					f.buf = append(f.buf[:0], 0xFE, 0xFE)
					f.inFrame = true
					f.seenOneFE = false
				} else {
					f.seenOneFE = true
				}
			} else {
				f.seenOneFE = false
			}
			continue
		}

		// Collapse extra leading 0xFE preambles (e.g. FE FE FE ...) into canonical FE FE.
		if len(f.buf) == 2 && b == 0xFE {
			continue
		}

		// 0xFC indicates CI-V bus collision: discard partial frame.
		if b == 0xFC {
			f.Reset()
			continue
		}

		// Unexpected 0xFE inside frame: restart framing from this byte.
		if b == 0xFE {
			f.buf = f.buf[:0]
			f.inFrame = false
			f.seenOneFE = true
			continue
		}

		f.buf = append(f.buf, b)
		if b == 0xFD {
			if len(f.buf) >= 6 { // FE FE <to> <from> <cmd> FD
				frame := make([]byte, len(f.buf))
				copy(frame, f.buf)
				frames = append(frames, frame)
			}
			f.Reset()
			continue
		}

		if len(f.buf) >= maxCIVFrameLen {
			f.Reset()
		}
	}
	return frames
}

func (f *Framer) Reset() {
	f.buf = f.buf[:0]
	f.inFrame = false
	f.seenOneFE = false
}

package civ

import (
	"sync"
	"sync/atomic"
	"time"
)

// Shim defines bidirectional CI-V translation between network client and physical IC-7300.
type Shim interface {
	// ClientToRadio translates a frame from network client to the physical radio.
	// If blocked is true, out is nil and localReply (if non-nil) should be returned directly to the client.
	ClientToRadio(frame []byte) (out []byte, localReply []byte, blocked bool)

	// RadioToClient translates a frame from the physical radio to zero or more frames for the network client.
	RadioToClient(frame []byte) [][]byte

	// MarkPTTOff synchronizes software state after a forced safety shutdown.
	MarkPTTOff()

	// IsInTX reports whether the software believes the radio is transmitting.
	IsInTX() bool
}

type ShimOptions struct {
	EmulatedAddr  byte   // e.g. 0xB6 (IC-7300MK2)
	RealAddr      byte   // e.g. 0x94 (IC-7300)
	EnableMK2Shim bool   // true to rewrite 0xB6 <-> 0x94 and 1A 05 menus
	TXEnabled     bool   // false enforces read-only safety guard (blocks PTT/CW/ATU Tune)
	SpectrumMode  string // "passthrough" or "reassemble"
	OnNAK         func(lastClientCmd []byte)
}

type modSourcePref int

const (
	modPrefAuto modSourcePref = iota
	modPrefLAN
	modPrefUSB
)

type levelCmdPref int

const (
	levelPrefUSB levelCmdPref = iota
	levelPrefLAN
)

type cachedReply struct {
	frame   []byte
	expires time.Time
}

// MK2Shim implements the IC-7300 <-> IC-7300MK2 protocol shim, safety guards, and spectrum processor.
type MK2Shim struct {
	opts  ShimOptions
	scope *ScopeProcessor

	mu               sync.Mutex
	dataOffModPref   modSourcePref
	data1ModPref     modSourcePref
	lastUSBLevelPref levelCmdPref
	lastClientFrame  []byte
	radioInTX        bool
	readCache        map[uint16]cachedReply // keyed by (cmd<<8)|sub for short-lived RX status caching

	BlockedDangerous atomic.Uint64
	BlockedTX        atomic.Uint64
	BlockedUnmapped  atomic.Uint64
	RadioNAKCount    atomic.Uint64
	CachedHits       atomic.Uint64
}

func NewMK2Shim(opts ShimOptions) *MK2Shim {
	return &MK2Shim{
		opts:             opts,
		scope:            NewScopeProcessor(opts.SpectrumMode),
		dataOffModPref:   modPrefLAN,
		data1ModPref:     modPrefLAN,
		lastUSBLevelPref: levelPrefLAN,
		readCache:        make(map[uint16]cachedReply),
	}
}

func makeNAK(clientFrame []byte) []byte {
	to := byte(0xE0)
	from := byte(0xB6)
	if len(clientFrame) >= 4 {
		to = clientFrame[3]
		from = clientFrame[2]
	}
	return []byte{0xFE, 0xFE, to, from, 0xFA, 0xFD}
}

// isDangerousFactoryCmd hard-blocks undocumented Icom factory adjustment commands (0x1A 0xD0..0xEF).
func isDangerousFactoryCmd(frame []byte) bool {
	if len(frame) < 7 {
		return false
	}
	return frame[4] == 0x1A && frame[5] >= 0xD0 && frame[5] <= 0xEF
}

// isTransmitCmd checks whether a CI-V command initiates RF transmission (PTT ON, CW key, ATU Tune).
func isTransmitCmd(frame []byte) bool {
	if len(frame) < 6 {
		return false
	}
	switch frame[4] {
	case 0x17: // Send CW message
		return true
	case 0x1C:
		if len(frame) >= 8 {
			// 1C 00 01 = TX ON (1C 00 query and 1C 00 00 RX/TX OFF remain permitted).
			if frame[5] == 0x00 && frame[6] != 0x00 {
				return true
			}
			// 1C 01 02 = ATU Start Tune (transmits carrier).
			if frame[5] == 0x01 && frame[6] == 0x02 {
				return true
			}
		}
	}
	return false
}

// IsSafetyCriticalFrame identifies commands that change the transmitter state,
// tune the ATU, send CW, or change radio power. These frames must never be
// silently dropped when a normal CI-V queue is full.
func IsSafetyCriticalFrame(frame []byte) bool {
	if len(frame) < 6 || frame[0] != 0xFE || frame[1] != 0xFE || frame[len(frame)-1] != 0xFD {
		return false
	}
	switch frame[4] {
	case 0x17, 0x18:
		return true
	case 0x1C:
		return frame[5] == 0x00 || frame[5] == 0x01
	default:
		return false
	}
}

// NAKForFrame returns a CI-V NAK addressed back to the requesting controller.
func NAKForFrame(frame []byte) []byte { return makeNAK(frame) }

// MK2 (IC-7300MK2) MOD Input values -> IC-7300 values.
// MK2:  0=MIC, 1=USB, 2=ACC, 3=MIC+USB, 4=MIC+ACC, 5=LAN
// 7300: 0=MIC, 1=ACC, 2=MIC+ACC, 3=USB, 4=MIC+USB
func mk2ModInputTo7300(v byte) (mapped byte, pref modSourcePref) {
	switch v {
	case 0x00:
		return 0x00, modPrefAuto // MIC -> MIC
	case 0x01:
		return 0x03, modPrefUSB // USB -> USB
	case 0x02:
		return 0x01, modPrefAuto // ACC -> ACC
	case 0x03:
		return 0x04, modPrefAuto // MIC+USB -> MIC+USB
	case 0x04:
		return 0x02, modPrefAuto // MIC+ACC -> MIC+ACC
	case 0x05:
		return 0x03, modPrefLAN // LAN -> USB
	default:
		return 0x03, modPrefLAN
	}
}

func ic7300ModInputToMK2(v byte, pref modSourcePref) byte {
	switch v {
	case 0x00:
		return 0x00 // MIC
	case 0x01:
		return 0x02 // ACC
	case 0x02:
		return 0x04 // MIC+ACC
	case 0x03:
		if pref == modPrefUSB {
			return 0x01 // USB
		}
		return 0x05 // LAN (default for network client)
	case 0x04:
		return 0x03 // MIC+USB
	default:
		return v
	}
}

func (s *MK2Shim) IsInTX() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.radioInTX && s.opts.TXEnabled
}

// MarkPTTOff clears software TX state after an independent safety shutdown.
func (s *MK2Shim) MarkPTTOff() {
	s.mu.Lock()
	s.radioInTX = false
	s.mu.Unlock()
}

func (s *MK2Shim) ClientToRadio(frame []byte) ([]byte, []byte, bool) {
	if len(frame) < 6 || frame[0] != 0xFE || frame[1] != 0xFE || frame[len(frame)-1] != 0xFD {
		return nil, nil, true
	}

	// Hard safety barrier #1: never allow undocumented factory/service CI-V commands.
	if isDangerousFactoryCmd(frame) {
		s.BlockedDangerous.Add(1)
		return nil, makeNAK(frame), true
	}

	// Hard safety barrier #2: read-only mode blocks PTT/CW/ATU Tune.
	if !s.opts.TXEnabled && isTransmitCmd(frame) {
		s.BlockedTX.Add(1)
		return nil, makeNAK(frame), true
	}

	// Track immediate PTT transitions (1C 00 01/00) so TX meters bypass RX cache without delay.
	if len(frame) >= 8 && frame[4] == 0x1C && frame[5] == 0x00 {
		s.mu.Lock()
		s.radioInTX = frame[6] != 0x00
		s.mu.Unlock()
	}

	out := make([]byte, len(frame))
	copy(out, frame)

	s.mu.Lock()
	s.lastClientFrame = append(s.lastClientFrame[:0], frame...)
	s.mu.Unlock()

	if !s.opts.EnableMK2Shim {
		return out, nil, false
	}

	// Rewrite destination CI-V address: 0xB6 -> 0x94.
	if out[2] == s.opts.EmulatedAddr {
		out[2] = s.opts.RealAddr
	}

	// Emulate IC-7300MK2 read-only Antenna query (0x12) since IC-7300 has a single antenna port (ANT1).
	if len(out) == 6 && out[4] == 0x12 {
		return nil, []byte{0xFE, 0xFE, frame[3], s.opts.EmulatedAddr, 0x12, 0x00, 0x00, 0xFD}, true
	}

	// Bandwidth optimization for 115200 bps waterfall:
	// SDR-Control polls TX meters (15 11..16) and static RX flags (1C 01, 1C 02) every 500ms.
	// While in RX, answering TX-only meters with 0000 and short-caching 1C 01/02/15 15 frees ~60%
	// of serial bus transactions so 0x27 spectrum sweeps stream uninterrupted.
	if len(out) == 7 {
		cmd, sub := out[4], out[5]
		s.mu.Lock()
		inTX := s.radioInTX && s.opts.TXEnabled
		s.mu.Unlock()

		if !inTX && cmd == 0x15 {
			switch sub {
			case 0x11, 0x12, 0x13, 0x14, 0x16: // Po, SWR, ALC, COMP, Id are always 0 during RX
				s.CachedHits.Add(1)
				return nil, []byte{0xFE, 0xFE, frame[3], s.opts.EmulatedAddr, 0x15, sub, 0x00, 0x00, 0xFD}, true
			}
		}
		if (cmd == 0x1C && (sub == 0x01 || sub == 0x02)) || (cmd == 0x15 && sub == 0x15) {
			key := uint16(cmd)<<8 | uint16(sub)
			now := time.Now()
			s.mu.Lock()
			entry, ok := s.readCache[key]
			s.mu.Unlock()
			if ok && now.Before(entry.expires) && len(entry.frame) >= 6 {
				reply := make([]byte, len(entry.frame))
				copy(reply, entry.frame)
				reply[2] = frame[3] // address back to querying controller (e.g. 0xE0 or 0xE1)
				s.CachedHits.Add(1)
				return nil, reply, true
			}
		}
	}

	// Invalidate short cache when client writes 1C 01 (ATU) or 1C 02 (TX Freq Mon).
	if len(out) > 7 && out[4] == 0x1C && (out[5] == 0x01 || out[5] == 0x02) {
		key := uint16(out[4])<<8 | uint16(out[5])
		s.mu.Lock()
		delete(s.readCache, key)
		s.mu.Unlock()
	}

	// Power-ON command (0x18 0x01) at 115200 bps requires ~150 wakeup 0xFE preamble bytes.
	if len(out) == 7 && out[4] == 0x18 && out[5] == 0x01 {
		wakeup := make([]byte, 150+len(out))
		for i := 0; i < 150; i++ {
			wakeup[i] = 0xFE
		}
		copy(wakeup[150:], out)
		return wakeup, nil, false
	}

	// Translate IC-7300MK2 1A 05 xx yy set/get commands to IC-7300 menu numbers.
	if len(out) >= 9 && out[4] == 0x1A && out[5] == 0x05 {
		hi, lo := out[6], out[7]
		hasVal := len(out) > 9 // byte before FD
		mapped := false
		if hi == 0x00 {
			switch lo {
			case 0x84: // MK2 Data Off Mod Input -> 7300 00 66
				mapped = true
				out[7] = 0x66
				if hasVal {
					mapped, pref := mk2ModInputTo7300(out[8])
					out[8] = mapped
					s.mu.Lock()
					s.dataOffModPref = pref
					s.mu.Unlock()
				}
			case 0x85: // MK2 DATA1 Mod Input -> 7300 00 67
				mapped = true
				out[7] = 0x67
				if hasVal {
					mapped, pref := mk2ModInputTo7300(out[8])
					out[8] = mapped
					s.mu.Lock()
					s.data1ModPref = pref
					s.mu.Unlock()
				}
			case 0x83: // MK2 LAN Mod Level -> 7300 USB Mod Level (00 65)
				mapped = true
				out[7] = 0x65
				s.mu.Lock()
				s.lastUSBLevelPref = levelPrefLAN
				s.mu.Unlock()
			case 0x81: // MK2 USB Mod Level -> 7300 USB Mod Level (00 65)
				mapped = true
				out[7] = 0x65
				s.mu.Lock()
				s.lastUSBLevelPref = levelPrefUSB
				s.mu.Unlock()
			case 0x82: // MK2 ACC1 Mod Level -> 7300 ACC1 Mod Level (00 64)
				mapped = true
				out[7] = 0x64
			case 0x89: // MK2 CI-V Transceive -> 7300 00 71
				mapped = true
				out[7] = 0x71
			case 0x91: // MK2 CI-V Output (ANT) -> 7300 00 61
				mapped = true
				out[7] = 0x61
			}
		} else if hi == 0x02 {
			switch lo {
			case 0x65: // MK2 NB Depth -> 7300 01 89
				mapped = true
				out[6], out[7] = 0x01, 0x89
			case 0x66: // MK2 NB Width -> 7300 01 90
				mapped = true
				out[6], out[7] = 0x01, 0x90
			case 0x67: // MK2 VOX Delay -> 7300 01 91
				mapped = true
				out[6], out[7] = 0x01, 0x91
			}
		}
		if !mapped {
			s.BlockedUnmapped.Add(1)
			return nil, makeNAK(frame), true
		}
	}

	return out, nil, false
}

func (s *MK2Shim) RadioToClient(frame []byte) [][]byte {
	if len(frame) < 6 || frame[0] != 0xFE || frame[1] != 0xFE || frame[len(frame)-1] != 0xFD {
		return nil
	}

	out := make([]byte, len(frame))
	copy(out, frame)

	if out[4] == 0xFA {
		s.RadioNAKCount.Add(1)
		if s.opts.OnNAK != nil {
			s.mu.Lock()
			last := append([]byte(nil), s.lastClientFrame...)
			s.mu.Unlock()
			s.opts.OnNAK(last)
		}
	}

	if s.opts.EnableMK2Shim {
		// Rewrite both <to> (echo) and <from> (response/transceive): 0x94 -> 0xB6.
		if out[2] == s.opts.RealAddr {
			out[2] = s.opts.EmulatedAddr
		}
		if out[3] == s.opts.RealAddr {
			out[3] = s.opts.EmulatedAddr
		}

		// Rewrite Read Transceiver ID (0x19 0x00 <id>) reply payload.
		if len(out) == 8 && out[4] == 0x19 && out[5] == 0x00 && out[6] == s.opts.RealAddr {
			out[6] = s.opts.EmulatedAddr
		}

		// Reverse-translate IC-7300 1A 05 xx yy responses & echoes back to IC-7300MK2.
		if len(out) >= 9 && out[4] == 0x1A && out[5] == 0x05 {
			hi, lo := out[6], out[7]
			hasVal := len(out) > 9
			if hi == 0x00 {
				switch lo {
				case 0x66: // 7300 Data Off Mod Input -> MK2 00 84
					out[7] = 0x84
					if hasVal {
						s.mu.Lock()
						pref := s.dataOffModPref
						s.mu.Unlock()
						out[8] = ic7300ModInputToMK2(out[8], pref)
					}
				case 0x67: // 7300 DATA1 Mod Input -> MK2 00 85
					out[7] = 0x85
					if hasVal {
						s.mu.Lock()
						pref := s.data1ModPref
						s.mu.Unlock()
						out[8] = ic7300ModInputToMK2(out[8], pref)
					}
				case 0x65: // 7300 USB Mod Level -> MK2 LAN(00 83) or USB(00 81)
					s.mu.Lock()
					pref := s.lastUSBLevelPref
					s.mu.Unlock()
					if pref == levelPrefLAN {
						out[7] = 0x83
					} else {
						out[7] = 0x81
					}
				case 0x64: // 7300 ACC1 Mod Level -> MK2 00 82
					out[7] = 0x82
				case 0x71: // 7300 CI-V Transceive -> MK2 00 89
					out[7] = 0x89
				case 0x61: // 7300 CI-V Output (ANT) -> MK2 00 91
					out[7] = 0x91
				}
			} else if hi == 0x01 {
				switch lo {
				case 0x89: // 7300 NB Depth -> MK2 02 65
					out[6], out[7] = 0x02, 0x65
				case 0x90: // 7300 NB Width -> MK2 02 66
					out[6], out[7] = 0x02, 0x66
				case 0x91: // 7300 VOX Delay -> MK2 02 67
					out[6], out[7] = 0x02, 0x67
				}
			}
		}
	}

	// Track real TX/RX state and populate short-lived RX status cache from real radio replies.
	if len(out) >= 8 && out[3] == s.opts.EmulatedAddr {
		switch out[4] {
		case 0x1C:
			if out[5] == 0x00 {
				s.mu.Lock()
				s.radioInTX = out[6] != 0x00
				s.mu.Unlock()
			} else if out[5] == 0x01 || out[5] == 0x02 {
				key := uint16(0x1C)<<8 | uint16(out[5])
				cp := append([]byte(nil), out...)
				s.mu.Lock()
				s.readCache[key] = cachedReply{frame: cp, expires: time.Now().Add(3 * time.Second)}
				s.mu.Unlock()
			}
		case 0x15:
			if out[5] == 0x15 { // Vd supply voltage changes slowly
				key := uint16(0x15)<<8 | uint16(0x15)
				cp := append([]byte(nil), out...)
				s.mu.Lock()
				s.readCache[key] = cachedReply{frame: cp, expires: time.Now().Add(3 * time.Second)}
				s.mu.Unlock()
			}
		}
	}

	return s.scope.Process(out)
}

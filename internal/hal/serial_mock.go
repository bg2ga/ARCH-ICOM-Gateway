package hal

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// MockIC7300 simulates an IC-7300 on a virtual CI-V serial port (default addr 0x94, echo back ON).
type MockIC7300 struct {
	addr   byte
	echoOn bool

	mu          sync.Mutex
	freqBCD     [5]byte // default 14.074.000 MHz
	mode        byte    // 0x01 = USB
	filter      byte    // 0x01 = FIL1
	dataOffMod  byte    // 0x03 = USB
	data1Mod    byte    // 0x03 = USB
	usbModLevel [2]byte // BCD 01 28
	txOn        bool
	scopeOn     bool

	rxPipeR *io.PipeReader
	rxPipeW *io.PipeWriter
	online  atomic.Bool

	scopeCancel context.CancelFunc
	scopeWG     sync.WaitGroup
}

func NewMockIC7300(addr byte) *MockIC7300 {
	if addr == 0 {
		addr = 0x94
	}
	return &MockIC7300{
		addr:        addr,
		echoOn:      true,
		freqBCD:     [5]byte{0x00, 0x40, 0x07, 0x14, 0x00}, // 14.074.000 Hz
		mode:        0x01,                                  // USB
		filter:      0x01,                                  // FIL1
		dataOffMod:  0x03,                                  // USB
		data1Mod:    0x03,                                  // USB
		usbModLevel: [2]byte{0x01, 0x28},
	}
}

func (m *MockIC7300) Open(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.online.Load() {
		return nil
	}
	m.rxPipeR, m.rxPipeW = io.Pipe()
	m.online.Store(true)
	return nil
}

func (m *MockIC7300) IsOnline() bool {
	return m.online.Load()
}

func (m *MockIC7300) Read(p []byte) (int, error) {
	m.mu.Lock()
	r := m.rxPipeR
	m.mu.Unlock()
	if r == nil {
		return 0, io.EOF
	}
	return r.Read(p)
}

func (m *MockIC7300) Close() error {
	m.stopScope()
	m.online.Store(false)
	m.mu.Lock()
	w := m.rxPipeW
	r := m.rxPipeR
	m.rxPipeW = nil
	m.rxPipeR = nil
	m.mu.Unlock()
	if w != nil {
		_ = w.Close()
	}
	if r != nil {
		_ = r.Close()
	}
	return nil
}

// EmitScopeSweep pushes one synthetic 11-fragment 0x27 0x00 waterfall sweep to the serial output.
func (m *MockIC7300) EmitScopeSweep(toAddr byte) {
	if !m.online.Load() {
		return
	}
	div1 := []byte{
		0xFE, 0xFE, toAddr, m.addr, 0x27, 0x00, 0x00, 0x01, 0x11,
		0x01, 0x00, 0x00, 0x00, 0x14, 0x00, 0x00, 0x00, 0x35, 0x14, 0x00, 0x00,
		0xFD,
	}
	m.writeOut(div1)
	for seq := 2; seq <= 10; seq++ {
		bcd := byte(((seq / 10) << 4) | (seq % 10))
		f := make([]byte, 0, 60)
		f = append(f, 0xFE, 0xFE, toAddr, m.addr, 0x27, 0x00, 0x00, bcd, 0x11)
		for i := 0; i < 50; i++ {
			f = append(f, byte((seq*7+i)%120))
		}
		f = append(f, 0xFD)
		m.writeOut(f)
	}
	div11 := make([]byte, 0, 35)
	div11 = append(div11, 0xFE, 0xFE, toAddr, m.addr, 0x27, 0x00, 0x00, 0x11, 0x11)
	for i := 0; i < 25; i++ {
		div11 = append(div11, byte(i*3))
	}
	div11 = append(div11, 0xFD)
	m.writeOut(div11)
}

func (m *MockIC7300) startScope(toAddr byte) {
	m.stopScope()
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.scopeCancel = cancel
	m.scopeOn = true
	m.mu.Unlock()

	m.scopeWG.Add(1)
	go func() {
		defer m.scopeWG.Done()
		// Emit one immediate sweep then periodically at ~5 fps.
		m.EmitScopeSweep(toAddr)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.EmitScopeSweep(toAddr)
			}
		}
	}()
}

func (m *MockIC7300) stopScope() {
	m.mu.Lock()
	cancel := m.scopeCancel
	m.scopeCancel = nil
	m.scopeOn = false
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		m.scopeWG.Wait()
	}
}

func (m *MockIC7300) writeOut(frame []byte) {
	m.mu.Lock()
	w := m.rxPipeW
	m.mu.Unlock()
	if w != nil {
		_, _ = w.Write(frame)
	}
}

// Write parses incoming CI-V frames, echoes them (if echoOn), and generates IC-7300 replies.
func (m *MockIC7300) Write(p []byte) (int, error) {
	if !m.online.Load() {
		return 0, io.ErrClosedPipe
	}
	if len(p) < 6 || p[0] != 0xFE || p[1] != 0xFE || p[len(p)-1] != 0xFD {
		return len(p), nil
	}

	frame := append([]byte(nil), p...)
	go func() {
		if m.echoOn {
			m.writeOut(frame)
		}
		// Only answer frames addressed to this radio (or broadcast 0x00).
		if frame[2] != m.addr && frame[2] != 0x00 {
			return
		}
		reply := m.handleCIV(frame)
		if reply != nil {
			m.writeOut(reply)
		}
	}()
	return len(p), nil
}

func (m *MockIC7300) handleCIV(frame []byte) []byte {
	from := frame[3]
	cmd := frame[4]
	okReply := []byte{0xFE, 0xFE, from, m.addr, 0xFB, 0xFD}
	nakReply := []byte{0xFE, 0xFE, from, m.addr, 0xFA, 0xFD}

	m.mu.Lock()
	defer m.mu.Unlock()

	switch cmd {
	case 0x03: // Read frequency
		out := []byte{0xFE, 0xFE, from, m.addr, 0x03}
		out = append(out, m.freqBCD[:]...)
		return append(out, 0xFD)

	case 0x05: // Set frequency (5B BCD)
		if len(frame) == 11 {
			copy(m.freqBCD[:], frame[5:10])
			return okReply
		}
		return nakReply

	case 0x04: // Read mode
		return []byte{0xFE, 0xFE, from, m.addr, 0x04, m.mode, m.filter, 0xFD}

	case 0x06: // Set mode
		if len(frame) >= 7 {
			m.mode = frame[5]
			if len(frame) >= 8 {
				m.filter = frame[6]
			}
			return okReply
		}
		return nakReply

	case 0x15: // Read meters
		if len(frame) >= 7 && frame[5] == 0x02 { // S-meter
			return []byte{0xFE, 0xFE, from, m.addr, 0x15, 0x02, 0x01, 0x20, 0xFD}
		}
		return nakReply

	case 0x19: // Transceiver ID
		if len(frame) >= 7 && frame[5] == 0x00 {
			return []byte{0xFE, 0xFE, from, m.addr, 0x19, 0x00, m.addr, 0xFD}
		}
		return nakReply

	case 0x1C: // TX/RX status
		if len(frame) >= 7 && frame[5] == 0x00 {
			if len(frame) == 7 {
				v := byte(0x00)
				if m.txOn {
					v = 0x01
				}
				return []byte{0xFE, 0xFE, from, m.addr, 0x1C, 0x00, v, 0xFD}
			}
			m.txOn = frame[6] != 0
			return okReply
		}
		return nakReply

	case 0x1A: // IC-7300 menus
		if len(frame) >= 9 && frame[5] == 0x05 && frame[6] == 0x00 {
			sub := frame[7]
			switch sub {
			case 0x65: // USB Mod Level
				if len(frame) == 9 {
					return []byte{0xFE, 0xFE, from, m.addr, 0x1A, 0x05, 0x00, 0x65, m.usbModLevel[0], m.usbModLevel[1], 0xFD}
				}
				if len(frame) == 11 {
					m.usbModLevel[0], m.usbModLevel[1] = frame[8], frame[9]
					return okReply
				}
			case 0x66: // Data Off Mod Input
				if len(frame) == 9 {
					return []byte{0xFE, 0xFE, from, m.addr, 0x1A, 0x05, 0x00, 0x66, m.dataOffMod, 0xFD}
				}
				if len(frame) == 10 && frame[8] <= 0x04 {
					m.dataOffMod = frame[8]
					return okReply
				}
			case 0x67: // DATA1 Mod Input
				if len(frame) == 9 {
					return []byte{0xFE, 0xFE, from, m.addr, 0x1A, 0x05, 0x00, 0x67, m.data1Mod, 0xFD}
				}
				if len(frame) == 10 && frame[8] <= 0x04 {
					m.data1Mod = frame[8]
					return okReply
				}
			}
		}
		return nakReply

	case 0x27: // Scope data output control (27 11 01/00)
		if len(frame) >= 8 && frame[5] == 0x11 {
			enable := frame[6] != 0
			m.mu.Unlock()
			if enable {
				m.startScope(from)
			} else {
				m.stopScope()
			}
			m.mu.Lock()
			return okReply
		}
		return okReply
	}

	return nakReply
}

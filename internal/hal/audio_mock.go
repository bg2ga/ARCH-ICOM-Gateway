package hal

import (
	"context"
	"encoding/binary"
	"math"
	"sync"
	"time"
)

// MockAudioEngine generates a deterministic 440Hz sine wave for RX and records TX PCM frames for tests.
type MockAudioEngine struct {
	mu       sync.Mutex
	txFrames [][]byte
	rxCancel context.CancelFunc
	rxWG     sync.WaitGroup
}

func NewMockAudioEngine() *MockAudioEngine {
	return &MockAudioEngine{}
}

func (m *MockAudioEngine) StartRX(ctx context.Context, format AudioFormat, onPCM func(s16le []byte)) error {
	m.stopRX()
	if format.SampleRate == 0 {
		format.SampleRate = 48000
	}
	if format.Channels == 0 {
		format.Channels = 1
	}

	rctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.rxCancel = cancel
	m.mu.Unlock()

	samplesPerFrame := int(format.SampleRate) / 50 // 20ms
	channels := int(format.Channels)

	m.rxWG.Add(1)
	go func() {
		defer m.rxWG.Done()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		phase := 0.0
		step := 2.0 * math.Pi * 440.0 / float64(format.SampleRate)

		for {
			select {
			case <-rctx.Done():
				return
			case <-ticker.C:
				buf := make([]byte, samplesPerFrame*channels*2)
				for i := 0; i < samplesPerFrame; i++ {
					s := int16(math.Sin(phase) * 12000.0)
					phase += step
					if phase >= 2.0*math.Pi {
						phase -= 2.0 * math.Pi
					}
					for ch := 0; ch < channels; ch++ {
						off := (i*channels + ch) * 2
						binary.LittleEndian.PutUint16(buf[off:off+2], uint16(s))
					}
				}
				if onPCM != nil {
					onPCM(buf)
				}
			}
		}
	}()
	return nil
}

func (m *MockAudioEngine) StartTX(ctx context.Context, format AudioFormat) (func(s16le []byte) error, error) {
	return func(s16le []byte) error {
		cp := make([]byte, len(s16le))
		copy(cp, s16le)
		m.mu.Lock()
		m.txFrames = append(m.txFrames, cp)
		m.mu.Unlock()
		return nil
	}, nil
}

func (m *MockAudioEngine) TXFrames() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.txFrames))
	copy(out, m.txFrames)
	return out
}

func (m *MockAudioEngine) stopRX() {
	m.mu.Lock()
	cancel := m.rxCancel
	m.rxCancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		m.rxWG.Wait()
	}
}

func (m *MockAudioEngine) Stop() error {
	m.stopRX()
	return nil
}

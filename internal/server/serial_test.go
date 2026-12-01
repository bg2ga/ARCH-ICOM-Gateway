package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"ic7300-lan-bridge/internal/civ"
	"ic7300-lan-bridge/internal/config"
)

type recordingSerial struct {
	mu     sync.Mutex
	online bool
	writes chan []byte
}

func newRecordingSerial() *recordingSerial {
	return &recordingSerial{online: true, writes: make(chan []byte, 16)}
}
func (s *recordingSerial) Open(context.Context) error {
	s.mu.Lock()
	s.online = true
	s.mu.Unlock()
	return nil
}
func (s *recordingSerial) Read([]byte) (int, error) { select {} }
func (s *recordingSerial) Write(p []byte) (int, error) {
	cp := append([]byte(nil), p...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.online {
		return 0, context.Canceled
	}
	s.writes <- cp
	return len(p), nil
}
func (s *recordingSerial) Close() error   { s.mu.Lock(); s.online = false; s.mu.Unlock(); return nil }
func (s *recordingSerial) IsOnline() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.online }

func testSerialServer(t *testing.T, cfg *config.Config, serial *recordingSerial, shim civ.Shim) *serialServer {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &serialServer{
		cfg: cfg, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), conn: conn,
		serial: serial, shim: shim, clients: map[string]*serialClient{},
		txQueue: make(chan []byte, 16), safetyQueue: make(chan []byte, 8),
		rxReplySig: make(chan struct{}, 1), pttTimeout: 50 * time.Millisecond,
		stopCh: make(chan struct{}),
	}
}

func TestSafetyQueuePreemptsNormalFrames(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Radio.TXEnabled = true
	serial := newRecordingSerial()
	shim := civ.NewMK2Shim(civ.ShimOptions{EmulatedAddr: 0xB6, RealAddr: 0x94, EnableMK2Shim: true, TXEnabled: true, SpectrumMode: config.SpectrumPassthrough})
	s := testSerialServer(t, cfg, serial, shim)
	pTTON := []byte{0xFE, 0xFE, 0x94, 0xE0, 0x1C, 0x00, 0x01, 0xFD}
	normal := []byte{0xFE, 0xFE, 0x94, 0xE0, 0x03, 0xFD}
	s.txQueue <- normal
	s.safetyQueue <- pTTON
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.serialWriteLoop(ctx) }()
	select {
	case got := <-serial.writes:
		if len(got) != len(pTTON) || got[4] != 0x1C {
			t.Fatalf("first write=%x, want PTT safety frame", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for serial write")
	}
	cancel()
	close(s.stopCh)
	<-done
}

func TestPTTWatchdogForcesOff(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Radio.TXEnabled = true
	serial := newRecordingSerial()
	shim := civ.NewMK2Shim(civ.ShimOptions{EmulatedAddr: 0xB6, RealAddr: 0x94, EnableMK2Shim: true, TXEnabled: true, SpectrumMode: config.SpectrumPassthrough})
	s := testSerialServer(t, cfg, serial, shim)
	on := []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0x01, 0xFD}
	if _, _, blocked := shim.ClientToRadio(on); blocked {
		t.Fatal("PTT ON unexpectedly blocked")
	}
	s.observeWrittenFrame([]byte{0xFE, 0xFE, 0x94, 0xE0, 0x1C, 0x00, 0x01, 0xFD})
	select {
	case got := <-serial.writes:
		if len(got) != 8 || got[4] != 0x1C || got[6] != 0x00 {
			t.Fatalf("watchdog wrote %x, want PTT OFF", got)
		}
	case <-time.After(time.Second):
		t.Fatal("PTT watchdog did not force OFF")
	}
	if shim.IsInTX() {
		t.Fatal("shim still reports TX after watchdog")
	}
}

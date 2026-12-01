package hal

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"go.bug.st/serial"
)

// RealSerialPort wraps go.bug.st/serial for macOS / Linux USB-UART devices.
// Note: Open() must only be called when explicitly configured with serial.driver="real".
type RealSerialPort struct {
	device   string
	baudRate int

	mu     sync.Mutex
	port   serial.Port
	online atomic.Bool
}

func NewRealSerialPort(device string, baudRate int) *RealSerialPort {
	if baudRate <= 0 {
		baudRate = 115200
	}
	return &RealSerialPort{
		device:   device,
		baudRate: baudRate,
	}
}

func (s *RealSerialPort) Open(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.port != nil {
		return nil
	}
	device := resolveSerialDevice(s.device)
	if device == "" {
		return fmt.Errorf("未检测到 USB 电台串口，请连接电台 USB 线")
	}
	mode := &serial.Mode{
		BaudRate: s.baudRate,
		DataBits: 8,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
		// Keep DTR/RTS low: with USB SEND / USB Keying mapped to them, a high line keys the transmitter.
		// Unix kernels still raise both for a few ms during open(), so the radio menus must stay OFF.
		InitialStatusBits: &serial.ModemOutputBits{RTS: false, DTR: false},
	}
	p, err := serial.Open(device, mode)
	if err != nil {
		return fmt.Errorf("open serial %s @ %d: %w", device, s.baudRate, err)
	}
	s.port = p
	s.online.Store(true)
	return nil
}

func (s *RealSerialPort) IsOnline() bool {
	return s.online.Load()
}

func (s *RealSerialPort) Read(p []byte) (int, error) {
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	if port == nil {
		return 0, fmt.Errorf("serial port %s not open", s.device)
	}
	n, err := port.Read(p)
	if err != nil {
		s.online.Store(false)
	}
	return n, err
}

func (s *RealSerialPort) Write(p []byte) (int, error) {
	s.mu.Lock()
	port := s.port
	s.mu.Unlock()
	if port == nil {
		return 0, fmt.Errorf("serial port %s not open", s.device)
	}
	n, err := port.Write(p)
	if err != nil {
		s.online.Store(false)
	}
	return n, err
}

func (s *RealSerialPort) Close() error {
	s.online.Store(false)
	s.mu.Lock()
	port := s.port
	s.port = nil
	s.mu.Unlock()
	if port != nil {
		return port.Close()
	}
	return nil
}

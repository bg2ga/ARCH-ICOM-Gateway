package hal

import "context"

// SerialPort abstracts a physical UART or a mock CI-V stream.
type SerialPort interface {
	Open(ctx context.Context) error
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
	IsOnline() bool
}

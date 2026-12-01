package hal

import "context"

// AudioFormat describes the S16LE PCM format exchanged between HAL Audio and the 50003 codec pipeline.
type AudioFormat struct {
	SampleRate uint32 // 48000, 24000, 16000, 12000, 8000
	Channels   uint8  // 1 or 2
}

// FrameBytes20ms returns the byte length of one 20ms S16LE PCM frame.
func (f AudioFormat) FrameBytes20ms() int {
	return int(f.SampleRate) * int(f.Channels) * 2 / 50
}

// AudioDeviceOption is one selectable capture or playback device.
type AudioDeviceOption struct {
	Name    string `json:"name"`
	UID     string `json:"uid"`
	Default bool   `json:"default"`
}

// AudioEngine abstracts CoreAudio / ALSA / Mock capture (RX from radio) and playback (TX to radio).
// All PCM exchanged with AudioEngine is S16LE at the requested AudioFormat; codec framing lives in server/audio.
type AudioEngine interface {
	StartRX(ctx context.Context, format AudioFormat, onPCM func(s16le []byte)) error
	StartTX(ctx context.Context, format AudioFormat) (writePCM func(s16le []byte) error, err error)
	Stop() error
}

// NullAudioEngine is a no-op AudioEngine used when audio is disabled.
type NullAudioEngine struct{}

func (NullAudioEngine) StartRX(context.Context, AudioFormat, func([]byte)) error { return nil }
func (NullAudioEngine) StartTX(context.Context, AudioFormat) (func([]byte) error, error) {
	return func([]byte) error { return nil }, nil
}
func (NullAudioEngine) Stop() error { return nil }

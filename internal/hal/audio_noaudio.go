//go:build noaudio

package hal

import (
	"context"
	"errors"
)

// NewMalgoAudioEngine returns an error stub when compiled with -tags noaudio (pure Go / CGO_ENABLED=0).
func NewMalgoAudioEngine(captureDevice, playbackDevice string) AudioEngine {
	return noAudioStub{}
}

type noAudioStub struct{ NullAudioEngine }

func ListAudioDevices() ([]string, error) {
	return nil, errors.New("malgo audio disabled at build time (-tags noaudio)")
}

func ListAudioDeviceOptions() ([]AudioDeviceOption, []AudioDeviceOption, error) {
	return nil, nil, errors.New("malgo audio disabled at build time (-tags noaudio)")
}

func (noAudioStub) StartRX(context.Context, AudioFormat, func([]byte)) error {
	return errors.New("malgo audio disabled at build time (-tags noaudio)")
}

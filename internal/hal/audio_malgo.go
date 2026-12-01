//go:build !noaudio

package hal

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/gen2brain/malgo"
)

func decodeDeviceUID(id malgo.DeviceID) string {
	rawHex := id.String()
	decoded, err := hex.DecodeString(rawHex)
	if err != nil {
		return rawHex
	}
	trimmed := bytes.TrimRight(decoded, "\x00")
	// Check if decoded bytes are printable ASCII (macOS CoreAudio UIDs are ASCII strings).
	for _, b := range trimmed {
		if b < 0x20 || b > 0x7E {
			return rawHex
		}
	}
	if len(trimmed) == 0 {
		return rawHex
	}
	return string(trimmed)
}

// MalgoAudioEngine implements AudioEngine via miniaudio (CoreAudio on macOS, ALSA/PulseAudio on Linux).
// miniaudio natively handles device resampling and channel mixing into the requested S16LE AudioFormat.
type MalgoAudioEngine struct {
	captureName  string
	playbackName string

	mu          sync.Mutex
	ctx         *malgo.AllocatedContext
	captureDev  *malgo.Device
	playbackDev *malgo.Device

	// Dedicated lightweight mutex for TX playback ring buffer so CoreAudio's RT callback
	// never contends with device init/uninit locks.
	txBufMu  sync.Mutex
	txBuf    *bytes.Buffer
	txBufMax int
}

func NewMalgoAudioEngine(captureDevice, playbackDevice string) *MalgoAudioEngine {
	return &MalgoAudioEngine{
		captureName:  captureDevice,
		playbackName: playbackDevice,
		txBuf:        bytes.NewBuffer(nil),
	}
}

func (e *MalgoAudioEngine) ensureContextLocked() error {
	if e.ctx != nil {
		return nil
	}
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return fmt.Errorf("init malgo context: %w", err)
	}
	e.ctx = ctx
	return nil
}

// ListAudioDeviceOptions returns structured capture and playback device choices.
func ListAudioDeviceOptions() ([]AudioDeviceOption, []AudioDeviceOption, error) {
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("init malgo context: %w", err)
	}
	defer func() {
		_ = ctx.Uninit()
		ctx.Free()
	}()

	list := func(dtype malgo.DeviceType) ([]AudioDeviceOption, error) {
		infos, err := ctx.Devices(dtype)
		if err != nil {
			return nil, err
		}
		out := make([]AudioDeviceOption, 0, len(infos))
		for _, info := range infos {
			out = append(out, AudioDeviceOption{
				Name: info.Name(), UID: decodeDeviceUID(info.ID), Default: info.IsDefault != 0,
			})
		}
		return out, nil
	}
	capture, err := list(malgo.Capture)
	if err != nil {
		return nil, nil, err
	}
	playback, err := list(malgo.Playback)
	if err != nil {
		return nil, nil, err
	}
	return capture, playback, nil
}

// ListAudioDevices returns human-readable lines for available capture and playback devices (with UID).
func ListAudioDevices() ([]string, error) {
	capture, playback, err := ListAudioDeviceOptions()
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, entry := range []struct {
		label string
		items []AudioDeviceOption
	}{{"CAPTURE ", capture}, {"PLAYBACK", playback}} {
		for i, item := range entry.items {
			def := ""
			if item.Default {
				def = " [default]"
			}
			lines = append(lines, fmt.Sprintf("%s #%d: name=%q uid=%q%s", entry.label, i, item.Name, item.UID, def))
		}
	}
	return lines, nil
}

func (e *MalgoAudioEngine) findDeviceIDLocked(devType malgo.DeviceType, nameOrUID string) (*malgo.DeviceID, error) {
	infos, err := e.ctx.Devices(devType)
	if err != nil {
		return nil, fmt.Errorf("enumerate audio devices: %w", err)
	}
	if IsAutoDevice(nameOrUID) {
		for _, info := range infos {
			if IsLikelyUSBAudio(info.Name()) {
				id := info.ID
				return &id, nil
			}
		}
		return nil, fmt.Errorf("未检测到 USB 电台声卡，请连接电台 USB 线")
	}
	needle := strings.ToLower(strings.TrimSpace(nameOrUID))
	// Prefer UID match first (supports both decoded CoreAudio UID like "140000" and raw hex ID).
	for _, info := range infos {
		uid := strings.ToLower(decodeDeviceUID(info.ID))
		raw := strings.ToLower(info.ID.String())
		if strings.Contains(uid, needle) || strings.Contains(raw, needle) {
			id := info.ID
			return &id, nil
		}
	}
	for _, info := range infos {
		if strings.Contains(strings.ToLower(info.Name()), needle) {
			id := info.ID
			return &id, nil
		}
	}
	// Older versions saved the ALSA card name. Depending on the Pi/PipeWire
	// setup, miniaudio may expose the same radio under a different name, so
	// fall back to the first ICOM-style USB audio endpoint.
	for _, info := range infos {
		if IsLikelyUSBAudio(info.Name()) {
			id := info.ID
			return &id, nil
		}
	}
	return nil, fmt.Errorf("audio device matching %q not found", nameOrUID)
}

func (e *MalgoAudioEngine) StartRX(ctx context.Context, format AudioFormat, onPCM func(s16le []byte)) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.captureDev != nil {
		e.captureDev.Uninit()
		e.captureDev = nil
	}
	if err := e.ensureContextLocked(); err != nil {
		return err
	}
	devID, err := e.findDeviceIDLocked(malgo.Capture, e.captureName)
	if err != nil {
		return err
	}

	devCfg := malgo.DefaultDeviceConfig(malgo.Capture)
	devCfg.Capture.Format = malgo.FormatS16
	devCfg.Capture.Channels = uint32(format.Channels)
	if devID != nil {
		devCfg.Capture.DeviceID = devID.Pointer()
	}
	devCfg.SampleRate = format.SampleRate
	devCfg.PeriodSizeInMilliseconds = 20

	frameBytes := format.FrameBytes20ms()
	var acc []byte

	callbacks := malgo.DeviceCallbacks{
		Data: func(_, input []byte, _ uint32) {
			if len(input) == 0 || onPCM == nil {
				return
			}
			acc = append(acc, input...)
			for len(acc) >= frameBytes {
				chunk := make([]byte, frameBytes)
				copy(chunk, acc[:frameBytes])
				acc = acc[frameBytes:]
				onPCM(chunk)
			}
		},
	}

	dev, err := malgo.InitDevice(e.ctx.Context, devCfg, callbacks)
	if err != nil {
		return fmt.Errorf("init capture device: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		return fmt.Errorf("start capture device: %w", err)
	}
	e.captureDev = dev
	return nil
}

func (e *MalgoAudioEngine) StartTX(ctx context.Context, format AudioFormat) (func(s16le []byte) error, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.playbackDev != nil {
		e.playbackDev.Uninit()
		e.playbackDev = nil
	}
	if err := e.ensureContextLocked(); err != nil {
		return nil, err
	}
	devID, err := e.findDeviceIDLocked(malgo.Playback, e.playbackName)
	if err != nil {
		return nil, err
	}

	e.txBufMu.Lock()
	e.txBuf.Reset()
	// Cap playback buffer at ~200ms to prevent unbounded latency growth.
	e.txBufMax = format.FrameBytes20ms() * 10
	e.txBufMu.Unlock()

	devCfg := malgo.DefaultDeviceConfig(malgo.Playback)
	devCfg.Playback.Format = malgo.FormatS16
	devCfg.Playback.Channels = uint32(format.Channels)
	if devID != nil {
		devCfg.Playback.DeviceID = devID.Pointer()
	}
	devCfg.SampleRate = format.SampleRate
	devCfg.PeriodSizeInMilliseconds = 20

	callbacks := malgo.DeviceCallbacks{
		Data: func(output, _ []byte, _ uint32) {
			e.txBufMu.Lock()
			n, _ := e.txBuf.Read(output)
			e.txBufMu.Unlock()
			for i := n; i < len(output); i++ {
				output[i] = 0
			}
		},
	}

	dev, err := malgo.InitDevice(e.ctx.Context, devCfg, callbacks)
	if err != nil {
		return nil, fmt.Errorf("init playback device: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		return nil, fmt.Errorf("start playback device: %w", err)
	}
	e.playbackDev = dev

	writeFn := func(s16le []byte) error {
		e.txBufMu.Lock()
		defer e.txBufMu.Unlock()
		if e.txBuf.Len()+len(s16le) > e.txBufMax {
			drop := e.txBuf.Len() + len(s16le) - e.txBufMax
			e.txBuf.Next(drop)
		}
		_, _ = e.txBuf.Write(s16le)
		return nil
	}
	return writeFn, nil
}

func (e *MalgoAudioEngine) Stop() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.captureDev != nil {
		e.captureDev.Uninit()
		e.captureDev = nil
	}
	if e.playbackDev != nil {
		e.playbackDev.Uninit()
		e.playbackDev = nil
	}
	if e.ctx != nil {
		_ = e.ctx.Uninit()
		e.ctx.Free()
		e.ctx = nil
	}
	return nil
}

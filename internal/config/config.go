package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

const (
	SpectrumPassthrough = "passthrough"
	SpectrumReassemble  = "reassemble"
)

type AuthConfig struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type RadioConfig struct {
	EmulatedModel     string `json:"emulated_model"`
	EmulatedCIVAddr   string `json:"emulated_civ_addr"`
	RealCIVAddr       string `json:"real_civ_addr"`
	MACAddress        string `json:"mac_address"`
	ConnectionType    string `json:"connection_type"`
	BaudRate          uint32 `json:"baud_rate"`
	EnableMK2Shim     bool   `json:"enable_mk2_shim"`
	SpectrumMode      string `json:"spectrum_mode"`
	SpectrumInterpFPS int    `json:"spectrum_interp_fps"` // 0 = off, e.g. 20 = smooth temporal interpolation (requires reassemble)
	TXEnabled         bool   `json:"tx_enabled"`
}

type SerialConfig struct {
	Driver              string `json:"driver"` // "real" or "mock"
	Device              string `json:"device"`
	BaudRate            int    `json:"baud_rate"`
	ReconnectIntervalMs int    `json:"reconnect_interval_ms"`
}

type AudioConfig struct {
	Driver         string `json:"driver"` // "malgo" or "mock" or "none"
	CaptureDevice  string `json:"capture_device"`
	PlaybackDevice string `json:"playback_device"`
	JitterBufferMs int    `json:"jitter_buffer_ms"`
}

type Config struct {
	BindAddr    string       `json:"bind_addr"`
	ControlPort uint16       `json:"control_port"`
	SerialPort  uint16       `json:"serial_port"`
	AudioPort   uint16       `json:"audio_port"`
	Auth        AuthConfig   `json:"auth"`
	Radio       RadioConfig  `json:"radio"`
	Serial      SerialConfig `json:"serial"`
	Audio       AudioConfig  `json:"audio"`
	LogLevel    string       `json:"log_level"`
}

func DefaultConfig() *Config {
	return &Config{
		BindAddr:    "0.0.0.0",
		ControlPort: 50001,
		SerialPort:  50002,
		AudioPort:   50003,
		Radio: RadioConfig{
			EmulatedModel:     "IC-7300",
			EmulatedCIVAddr:   "0x94",
			RealCIVAddr:       "0x94",
			MACAddress:        "00:90:C7:73:00:02",
			ConnectionType:    "FTTH",
			BaudRate:          115200,
			EnableMK2Shim:     false,
			SpectrumMode:      SpectrumReassemble,
			SpectrumInterpFPS: 30,
			TXEnabled:         false,
		},
		Serial: SerialConfig{
			Driver:              "real",
			Device:              "auto",
			BaudRate:            115200,
			ReconnectIntervalMs: 2000,
		},
		Audio: AudioConfig{
			Driver:         "malgo",
			CaptureDevice:  "auto",
			PlaybackDevice: "auto",
			JitterBufferMs: 60,
		},
		LogLevel: "info",
	}
}

func Load(path string) (*Config, error) {
	cfg := DefaultConfig()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	if v := strings.TrimSpace(os.Getenv("ICOM_BRIDGE_USER")); v != "" {
		cfg.Auth.Username = v
	}
	if v := os.Getenv("ICOM_BRIDGE_PASS"); v != "" {
		cfg.Auth.Password = v
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) Validate() error {
	c.BindAddr = strings.TrimSpace(c.BindAddr)
	if c.BindAddr == "" {
		c.BindAddr = "0.0.0.0"
	}
	bindIP := net.ParseIP(c.BindAddr)
	if bindIP == nil || bindIP.To4() == nil {
		return fmt.Errorf("bind_addr must be a valid IPv4 address, got %q", c.BindAddr)
	}
	zeroPorts := 0
	for _, port := range []uint16{c.ControlPort, c.SerialPort, c.AudioPort} {
		if port == 0 {
			zeroPorts++
		}
	}
	if zeroPorts != 0 && zeroPorts != 3 {
		return errors.New("control_port, serial_port and audio_port must be all zero for ephemeral test ports or all non-zero")
	}
	if zeroPorts == 0 && (c.ControlPort == c.SerialPort || c.ControlPort == c.AudioPort || c.SerialPort == c.AudioPort) {
		return errors.New("control_port, serial_port and audio_port must be different")
	}
	if strings.TrimSpace(c.Auth.Username) == "" || strings.TrimSpace(c.Auth.Password) == "" {
		return errors.New("auth username and password must be non-empty")
	}
	if len(c.Auth.Username) > 16 || len(c.Auth.Password) > 16 {
		return errors.New("auth username and password must be <= 16 ASCII chars")
	}
	emuCIV, err := ParseHexByte(c.Radio.EmulatedCIVAddr)
	if err != nil {
		return fmt.Errorf("invalid emulated_civ_addr: %w", err)
	}
	realCIV, err := ParseHexByte(c.Radio.RealCIVAddr)
	if err != nil {
		return fmt.Errorf("invalid real_civ_addr: %w", err)
	}
	if _, err := ParseMAC(c.Radio.MACAddress); err != nil {
		return fmt.Errorf("invalid mac_address: %w", err)
	}
	c.Radio.EmulatedModel = strings.TrimSpace(c.Radio.EmulatedModel)
	if c.Radio.EmulatedModel == "" {
		return errors.New("radio.emulated_model must be non-empty")
	}
	if c.Radio.EnableMK2Shim {
		if !strings.EqualFold(c.Radio.EmulatedModel, "IC-7300MK2") || emuCIV != 0xB6 || realCIV != 0x94 {
			return errors.New("enable_mk2_shim requires emulated_model IC-7300MK2, emulated CI-V 0xB6 and real CI-V 0x94")
		}
	} else if emuCIV != realCIV {
		return errors.New("emulated and real CI-V addresses must match when MK2 shim is disabled")
	}
	switch c.Radio.SpectrumMode {
	case SpectrumPassthrough, SpectrumReassemble:
	default:
		return fmt.Errorf("invalid spectrum_mode %q (want %q or %q)", c.Radio.SpectrumMode, SpectrumPassthrough, SpectrumReassemble)
	}
	if c.Radio.SpectrumInterpFPS < 0 || c.Radio.SpectrumInterpFPS > 60 {
		return fmt.Errorf("invalid spectrum_interp_fps %d (want 0..60)", c.Radio.SpectrumInterpFPS)
	}
	if c.Radio.BaudRate < 300 || c.Radio.BaudRate > 921600 {
		return fmt.Errorf("invalid radio baud_rate %d", c.Radio.BaudRate)
	}
	switch c.Serial.Driver {
	case "real":
		c.Serial.Device = strings.TrimSpace(c.Serial.Device)
		if c.Serial.Device == "" {
			c.Serial.Device = "auto"
		}
	case "mock":
	default:
		return fmt.Errorf("invalid serial.driver %q (want real or mock)", c.Serial.Driver)
	}
	if c.Serial.BaudRate < 300 || c.Serial.BaudRate > 921600 {
		return fmt.Errorf("invalid serial baud_rate %d", c.Serial.BaudRate)
	}
	if c.Serial.ReconnectIntervalMs < 100 || c.Serial.ReconnectIntervalMs > 60000 {
		return fmt.Errorf("invalid reconnect_interval_ms %d (want 100..60000)", c.Serial.ReconnectIntervalMs)
	}
	switch c.Audio.Driver {
	case "malgo", "mock", "none":
	default:
		return fmt.Errorf("invalid audio.driver %q (want malgo, mock or none)", c.Audio.Driver)
	}
	if c.Serial.Driver == "mock" {
		c.Audio.Driver = "mock"
		c.Audio.CaptureDevice = ""
		c.Audio.PlaybackDevice = ""
	}
	if c.Serial.Driver == "real" && c.Audio.Driver == "mock" {
		return errors.New("audio.driver=mock requires serial.driver=mock")
	}
	if c.Audio.Driver == "malgo" {
		c.Audio.CaptureDevice = strings.TrimSpace(c.Audio.CaptureDevice)
		c.Audio.PlaybackDevice = strings.TrimSpace(c.Audio.PlaybackDevice)
		if c.Audio.CaptureDevice == "" {
			c.Audio.CaptureDevice = "auto"
		}
		if c.Audio.PlaybackDevice == "" {
			c.Audio.PlaybackDevice = "auto"
		}
	}
	if c.Audio.JitterBufferMs <= 0 {
		c.Audio.JitterBufferMs = 60
	}
	if c.Audio.JitterBufferMs > 2000 {
		return fmt.Errorf("invalid jitter_buffer_ms %d (want 1..2000)", c.Audio.JitterBufferMs)
	}
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "", "debug", "info", "warn", "warning", "error":
		if c.LogLevel == "" {
			c.LogLevel = "info"
		}
	default:
		return fmt.Errorf("invalid log_level %q", c.LogLevel)
	}
	return nil
}

func (c *Config) EmulatedCIVByte() byte {
	b, _ := ParseHexByte(c.Radio.EmulatedCIVAddr)
	return b
}

func (c *Config) RealCIVByte() byte {
	b, _ := ParseHexByte(c.Radio.RealCIVAddr)
	return b
}

func (c *Config) MACBytes() [6]byte {
	m, _ := ParseMAC(c.Radio.MACAddress)
	return m
}

func ParseHexByte(s string) (byte, error) {
	s = strings.TrimSpace(s)
	v, err := strconv.ParseUint(s, 0, 8)
	if err != nil {
		return 0, err
	}
	return byte(v), nil
}

func ParseMAC(s string) ([6]byte, error) {
	var out [6]byte
	cleaned := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), ":", ""), "-", "")
	if len(cleaned) != 12 {
		return out, fmt.Errorf("expected 6-byte MAC, got %q", s)
	}
	b, err := hex.DecodeString(cleaned)
	if err != nil {
		return out, err
	}
	copy(out[:], b)
	return out, nil
}

package server

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sync"
	"time"

	"ic7300-lan-bridge/internal/civ"
	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/session"
)

// Bridge coordinates the three Icom LAN UDP servers (50001/50002/50003) and HAL devices.
type Bridge struct {
	cfg    *config.Config
	logger *slog.Logger
	serial hal.SerialPort
	audio  hal.AudioEngine
	shim   *civ.MK2Shim

	ctrlConn   *net.UDPConn
	serialConn *net.UDPConn
	audioConn  *net.UDPConn

	ctrl   *controlServer
	serSrv *serialServer
	audSrv *audioServer

	// Optional hook to override session timers during fast automated tests.
	SessionTimings func(*session.Config)

	stopOnce sync.Once
	wg       sync.WaitGroup
}

func NewBridge(cfg *config.Config, logger *slog.Logger, serial hal.SerialPort, audio hal.AudioEngine) *Bridge {
	if logger == nil {
		logger = slog.Default()
	}
	if audio == nil {
		audio = hal.NullAudioEngine{}
	}
	shim := civ.NewMK2Shim(civ.ShimOptions{
		EmulatedAddr:  cfg.EmulatedCIVByte(),
		RealAddr:      cfg.RealCIVByte(),
		EnableMK2Shim: cfg.Radio.EnableMK2Shim,
		TXEnabled:     cfg.Radio.TXEnabled,
		SpectrumMode:  cfg.Radio.SpectrumMode,
		OnNAK: func(lastCmd []byte) {
			logger.Debug("radio returned FA (NAK)", "last_client_cmd", fmt.Sprintf("%X", lastCmd))
		},
	})
	return &Bridge{
		cfg:    cfg,
		logger: logger,
		serial: serial,
		audio:  audio,
		shim:   shim,
	}
}

// StatusSnapshot summarizes live bridge metrics for local UI/admin inspection.
type StatusSnapshot struct {
	Running           bool    `json:"running"`
	SerialOnline      bool    `json:"serial_online"`
	RadioPoweredOn    bool    `json:"radio_powered_on"`
	FreqHz            uint64  `json:"freq_hz"`
	Model             string  `json:"model"`
	TXEnabled         bool    `json:"tx_enabled"`
	RadioInTX         bool    `json:"radio_in_tx"`
	SpectrumMode      string  `json:"spectrum_mode"`
	SpectrumInterpFPS int     `json:"spectrum_interp_fps"`
	ClientConnected   bool    `json:"client_connected"`
	ClientName        string  `json:"client_name"`
	ClientIP          string  `json:"client_ip"`
	RawFPS            float64 `json:"raw_fps"`
	OutFPS            float64 `json:"out_fps"`
	RXPeak            int32   `json:"rx_peak"`
	TXPeak            int32   `json:"tx_peak"`
	RXDBFS            float64 `json:"rx_dbfs"`
	TXDBFS            float64 `json:"tx_dbfs"`
}

func (b *Bridge) Snapshot() StatusSnapshot {
	snap := StatusSnapshot{
		Running:           b.ctrlConn != nil,
		SerialOnline:      b.serial != nil && b.serial.IsOnline(),
		Model:             b.cfg.Radio.EmulatedModel,
		TXEnabled:         b.cfg.Radio.TXEnabled,
		RadioInTX:         b.shim != nil && b.shim.IsInTX(),
		SpectrumMode:      b.cfg.Radio.SpectrumMode,
		SpectrumInterpFPS: b.cfg.Radio.SpectrumInterpFPS,
	}
	if b.ctrl != nil {
		snap.ClientConnected, snap.ClientName, snap.ClientIP = b.ctrl.activeClientInfo()
	}
	if b.serSrv != nil {
		snap.RadioPoweredOn, snap.FreqHz = b.serSrv.radioStatus()
		snap.RawFPS = float64(b.serSrv.lastRawFPS.Load()) / 10.0
		snap.OutFPS = float64(b.serSrv.lastOutFPS.Load()) / 10.0
	}
	if b.audSrv != nil {
		snap.RXPeak, snap.TXPeak = b.audSrv.currentPeaks()
		snap.RXDBFS = s16PeakToDBFS(snap.RXPeak)
		snap.TXDBFS = s16PeakToDBFS(snap.TXPeak)
	}
	return snap
}

func s16PeakToDBFS(peak int32) float64 {
	if peak <= 0 {
		return -120
	}
	if peak > 32767 {
		peak = 32767
	}
	db := 20 * math.Log10(float64(peak)/32768.0)
	if db < -120 {
		return -120
	}
	return math.Round(db*10) / 10
}

func (b *Bridge) writeSerial(frame []byte) error {
	if b.serSrv != nil {
		return b.serSrv.writeImmediate(frame)
	}
	if b.serial == nil || !b.serial.IsOnline() {
		return fmt.Errorf("serial port is offline")
	}
	_, err := b.serial.Write(frame)
	return err
}

// PowerOn sends CI-V 0x18 0x01 with 160 wakeup 0xFE preamble bytes over the active serial port.
func (b *Bridge) PowerOn() error {
	if b.serial == nil || !b.serial.IsOnline() {
		return fmt.Errorf("serial port is offline")
	}
	addr := b.cfg.RealCIVByte()
	pkt := make([]byte, 0, 167)
	for i := 0; i < 160; i++ {
		pkt = append(pkt, 0xFE)
	}
	pkt = append(pkt, 0xFE, 0xFE, addr, 0xE0, 0x18, 0x01, 0xFD)
	b.logger.Info("sending CI-V Power-ON via active bridge", "addr", fmt.Sprintf("0x%02X", addr))
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := b.writeSerial(pkt); err != nil {
			lastErr = err
		}
		time.Sleep(120 * time.Millisecond)
	}
	return lastErr
}

// PowerOff safely sends PTT OFF (1C 00 00) followed by CI-V Power-OFF (18 00) over the active serial port.
func (b *Bridge) PowerOff() error {
	if b.serial == nil || !b.serial.IsOnline() {
		return fmt.Errorf("serial port is offline")
	}
	addr := b.cfg.RealCIVByte()
	b.logger.Info("sending CI-V Power-OFF via active bridge", "addr", fmt.Sprintf("0x%02X", addr))
	_ = b.writeSerial([]byte{0xFE, 0xFE, addr, 0xE0, 0x1C, 0x00, 0x00, 0xFD})
	if b.shim != nil {
		b.shim.MarkPTTOff()
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if writeErr := b.writeSerial([]byte{0xFE, 0xFE, addr, 0xE0, 0x18, 0x00, 0xFD}); writeErr != nil {
			err = writeErr
		}
		time.Sleep(120 * time.Millisecond)
	}
	if err == nil && b.serSrv != nil {
		b.serSrv.lastRadioRxNano.Store(0)
		b.serSrv.lastFreqHz.Store(0)
	}
	return err
}

// SetGatewayCredentials updates the RS-BA1 login used by the running control server.
func (b *Bridge) SetGatewayCredentials(username, password string) {
	if b.ctrl != nil {
		b.ctrl.setGatewayCredentials(username, password)
	}
}

func (b *Bridge) Shim() *civ.MK2Shim { return b.shim }

func (b *Bridge) ControlAddr() *net.UDPAddr { return b.ctrlConn.LocalAddr().(*net.UDPAddr) }
func (b *Bridge) SerialAddr() *net.UDPAddr  { return b.serialConn.LocalAddr().(*net.UDPAddr) }
func (b *Bridge) AudioAddr() *net.UDPAddr   { return b.audioConn.LocalAddr().(*net.UDPAddr) }

func detectLocalIP(bindAddr string) net.IP {
	if ip := net.ParseIP(bindAddr); ip != nil && !ip.IsUnspecified() {
		if v4 := ip.To4(); v4 != nil {
			return v4
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if ipnet, ok := a.(*net.IPNet); ok {
					if v4 := ipnet.IP.To4(); v4 != nil {
						return v4
					}
				}
			}
		}
	}
	return net.IPv4(127, 0, 0, 1)
}

func bindUDP(bindAddr string, port uint16) (*net.UDPConn, error) {
	ip := net.ParseIP(bindAddr)
	if ip == nil {
		return nil, fmt.Errorf("invalid bind address %q", bindAddr)
	}
	v4 := ip.To4()
	if v4 == nil {
		return nil, fmt.Errorf("bind address must be IPv4: %q", bindAddr)
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: v4, Port: int(port)})
}

func (b *Bridge) Start(ctx context.Context) error {
	var err error
	if b.ctrlConn, err = bindUDP(b.cfg.BindAddr, b.cfg.ControlPort); err != nil {
		return fmt.Errorf("bind control port %d: %w", b.cfg.ControlPort, err)
	}
	if b.serialConn, err = bindUDP(b.cfg.BindAddr, b.cfg.SerialPort); err != nil {
		_ = b.ctrlConn.Close()
		return fmt.Errorf("bind serial port %d: %w", b.cfg.SerialPort, err)
	}
	if b.audioConn, err = bindUDP(b.cfg.BindAddr, b.cfg.AudioPort); err != nil {
		_ = b.ctrlConn.Close()
		_ = b.serialConn.Close()
		return fmt.Errorf("bind audio port %d: %w", b.cfg.AudioPort, err)
	}

	localIP := detectLocalIP(b.cfg.BindAddr)

	// Open serial port initially (non-fatal if offline; serialReadLoop handles hot reconnect).
	_ = b.serial.Open(ctx)

	b.ctrl = newControlServer(
		b.cfg, b.logger, b.ctrlConn, localIP,
		func() uint16 { return uint16(b.SerialAddr().Port) },
		func() uint16 { return uint16(b.AudioAddr().Port) },
		func() bool { return b.serial.IsOnline() },
		func(p StreamParams) {
			// Data streams are intentionally re-created after the control stream
			// becomes active. This prevents stale sessions from a previous operator
			// or a second local process from remaining authorized by source IP.
			if b.serSrv != nil {
				b.serSrv.disconnectByIP(p.ClientIP)
			}
			if b.audSrv != nil {
				b.audSrv.disconnectByIP(p.ClientIP)
			}
			b.logger.Info("bridge stream activated", "client", p.ClientName, "ip", p.ClientIP.String())
		},
		func(ip net.IP) {
			if b.serSrv != nil {
				b.serSrv.disconnectByIP(ip)
			}
			if b.audSrv != nil {
				b.audSrv.disconnectByIP(ip)
			}
		},
		b.SessionTimings,
	)

	b.serSrv = newSerialServer(
		b.cfg, b.logger, b.serialConn, localIP,
		b.serial, b.shim, b.ctrl.isAuthorizedIP, b.SessionTimings,
	)
	b.audSrv = newAudioServer(
		b.cfg, b.logger, b.audioConn, localIP,
		b.audio, b.ctrl.isAuthorizedIP,
		func(ip net.IP, reason string) {
			if b.serSrv != nil {
				b.serSrv.forcePTTOff("audio " + reason)
			}
		},
		b.SessionTimings,
	)

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.ctrl.run()
	}()
	b.serSrv.start(ctx)
	b.audSrv.start(ctx)

	b.logger.Info("icom-lan-bridge started",
		"control", b.ControlAddr().String(),
		"serial", b.SerialAddr().String(),
		"audio", b.AudioAddr().String(),
		"model", b.cfg.Radio.EmulatedModel,
		"civ", b.cfg.Radio.EmulatedCIVAddr,
		"shim", b.cfg.Radio.EnableMK2Shim,
		"spectrum", b.cfg.Radio.SpectrumMode,
		"tx_enabled", b.cfg.Radio.TXEnabled,
	)
	return nil
}

func (b *Bridge) Stop() {
	b.stopOnce.Do(func() {
		if b.ctrlConn != nil {
			_ = b.ctrlConn.Close()
		}
		if b.serialConn != nil {
			_ = b.serialConn.Close()
		}
		if b.audioConn != nil {
			_ = b.audioConn.Close()
		}
		if b.ctrl != nil {
			b.ctrl.closeAll()
		}
		if b.serSrv != nil {
			b.serSrv.stop()
		}
		if b.audSrv != nil {
			b.audSrv.stop()
		}
		b.wg.Wait()
	})
}

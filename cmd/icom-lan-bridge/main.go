package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ic7300-lan-bridge/internal/admin"
	"ic7300-lan-bridge/internal/civ"
	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/server"
)

func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func decodeBCDFreqHz(bcd []byte) uint64 {
	if len(bcd) != 5 {
		return 0
	}
	var hz uint64
	var mult uint64 = 1
	for _, b := range bcd {
		lo := uint64(b & 0x0F)
		hi := uint64(b >> 4)
		hz += lo * mult
		mult *= 10
		hz += hi * mult
		mult *= 10
	}
	return hz
}

func runPowerOn(serialPort hal.SerialPort, radioAddr byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if err := serialPort.Open(ctx); err != nil {
		return err
	}
	defer serialPort.Close()

	pkt := make([]byte, 0, 167)
	for i := 0; i < 160; i++ {
		pkt = append(pkt, 0xFE)
	}
	pkt = append(pkt, 0xFE, 0xFE, radioAddr, 0xE0, 0x18, 0x01, 0xFD)

	fmt.Printf("Sending CI-V Power-ON (18 01) with 160 wakeup preambles to addr 0x%02X...\n", radioAddr)
	if _, err := serialPort.Write(pkt); err != nil {
		return fmt.Errorf("write power-on: %w", err)
	}

	frameCh := make(chan []byte, 32)
	go func() {
		framer := civ.NewFramer()
		buf := make([]byte, 256)
		for {
			n, err := serialPort.Read(buf)
			if err != nil {
				return
			}
			for _, f := range framer.Feed(buf[:n]) {
				select {
				case frameCh <- f:
				default:
				}
			}
		}
	}()

	pollTicker := time.NewTicker(800 * time.Millisecond)
	defer pollTicker.Stop()

	var gotPowerAck bool
	readFreqCmd := []byte{0xFE, 0xFE, radioAddr, 0xE0, 0x03, 0xFD}

	for {
		select {
		case <-ctx.Done():
			if gotPowerAck {
				fmt.Println("Power-ON ACK (FB) received (radio is booting).")
				return nil
			}
			return fmt.Errorf("timed out waiting for radio response after Power-ON")
		case <-pollTicker.C:
			_, _ = serialPort.Write(readFreqCmd)
		case f := <-frameCh:
			if len(f) == 6 && f[3] == radioAddr && f[4] == 0xFB {
				gotPowerAck = true
				fmt.Println("Received Power-ON ACK (FB) from radio.")
			}
			if len(f) == 11 && f[3] == radioAddr && f[4] == 0x03 {
				hz := decodeBCDFreqHz(f[5:10])
				fmt.Printf("Radio is ON and responding! Current frequency: %.6f MHz (%d Hz)\n", float64(hz)/1e6, hz)
				return nil
			}
		}
	}
}

func runPowerOff(serialPort hal.SerialPort, radioAddr byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := serialPort.Open(ctx); err != nil {
		return err
	}
	defer serialPort.Close()

	// Always ensure PTT OFF before powering down.
	_, _ = serialPort.Write([]byte{0xFE, 0xFE, radioAddr, 0xE0, 0x1C, 0x00, 0x00, 0xFD})
	time.Sleep(30 * time.Millisecond)

	fmt.Printf("Sending CI-V Power-OFF (18 00) to addr 0x%02X...\n", radioAddr)
	if _, err := serialPort.Write([]byte{0xFE, 0xFE, radioAddr, 0xE0, 0x18, 0x00, 0xFD}); err != nil {
		return fmt.Errorf("write power-off: %w", err)
	}

	frameCh := make(chan []byte, 16)
	go func() {
		framer := civ.NewFramer()
		buf := make([]byte, 256)
		for {
			n, err := serialPort.Read(buf)
			if err != nil {
				return
			}
			for _, f := range framer.Feed(buf[:n]) {
				select {
				case frameCh <- f:
				default:
				}
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			fmt.Println("Power-OFF command sent (radio may already be powered off).")
			return nil
		case f := <-frameCh:
			if len(f) == 6 && f[3] == radioAddr && f[4] == 0xFB {
				fmt.Println("Received Power-OFF ACK (FB) from radio.")
				return nil
			}
		}
	}
}

func runProbeRadio(serialPort hal.SerialPort, radioAddr byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()

	type probeResult struct {
		PoweredOn bool   `json:"powered_on"`
		FreqHz    uint64 `json:"freq_hz"`
	}

	if err := serialPort.Open(ctx); err != nil {
		return err
	}
	defer serialPort.Close()

	frameCh := make(chan []byte, 16)
	go func() {
		framer := civ.NewFramer()
		buf := make([]byte, 256)
		for {
			n, err := serialPort.Read(buf)
			if err != nil {
				return
			}
			for _, f := range framer.Feed(buf[:n]) {
				select {
				case frameCh <- f:
				default:
				}
			}
		}
	}()

	_, _ = serialPort.Write([]byte{0xFE, 0xFE, radioAddr, 0xE0, 0x03, 0xFD})

	for {
		select {
		case <-ctx.Done():
			_ = json.NewEncoder(os.Stdout).Encode(probeResult{PoweredOn: false, FreqHz: 0})
			return nil
		case f := <-frameCh:
			if len(f) == 11 && f[3] == radioAddr && f[4] == 0x03 {
				hz := decodeBCDFreqHz(f[5:10])
				_ = json.NewEncoder(os.Stdout).Encode(probeResult{PoweredOn: true, FreqHz: hz})
				return nil
			}
		}
	}
}

func startAdminServer(addr string, bridge *server.Bridge, logger *slog.Logger) (*http.Server, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid admin-addr %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("admin-addr %q must bind to loopback (127.0.0.1)", addr)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(bridge.Snapshot())
	})
	mux.HandleFunc("/power/on", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := bridge.PowerOn(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"action":"power_on"}`))
	})
	mux.HandleFunc("/power/off", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := bridge.PowerOff(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"action":"power_off"}`))
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Warn("admin server stopped", "err", err)
		}
	}()
	logger.Info("local admin API listening", "addr", ln.Addr().String())
	return srv, nil
}

func main() {
	cfgPath := flag.String("config", "", "path to JSON config file")
	listAudio := flag.Bool("list-audio", false, "list available audio capture/playback devices with UIDs and exit")
	powerOn := flag.Bool("power-on", false, "send CI-V Power-ON (0x18 0x01) to configured serial device, verify frequency read, and exit")
	powerOff := flag.Bool("power-off", false, "send CI-V Power-OFF (0x18 0x00) to configured serial device and exit")
	probeRadio := flag.Bool("probe-radio", false, "send read-only 0x03 frequency query to detect radio power state as JSON and exit")
	adminAddr := flag.String("admin-addr", "", "optional loopback HTTP control API address for desktop app (e.g. 127.0.0.1:50010)")
	webAddr := flag.String("web-addr", "127.0.0.1:8088", "web console listen address")
	webConfigPath := flag.String("web-config", "", "path to web admin credential file")
	serviceName := flag.String("service-name", "arch-icom-gateway.service", "systemd service name for web actions")
	initWeb := flag.Bool("init-web", false, "initialize web admin credentials and exit")
	flag.Parse()

	if *initWeb {
		if strings.TrimSpace(*webConfigPath) == "" {
			fmt.Fprintln(os.Stderr, "-web-config is required with -init-web")
			os.Exit(1)
		}
		_, note, err := admin.LoadAuth(*webConfigPath, os.Getenv("ARCH_GATEWAY_ADMIN_PASSWORD"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "init web credentials failed: %v\n", err)
			os.Exit(1)
		}
		if note != "" {
			fmt.Println("initial admin password file:", note)
		}
		return
	}

	if *listAudio {
		lines, err := hal.ListAudioDevices()
		if err != nil {
			fmt.Fprintf(os.Stderr, "list audio error: %v\n", err)
			os.Exit(1)
		}
		for _, line := range lines {
			fmt.Println(line)
		}
		return
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))

	var serialPort hal.SerialPort
	switch cfg.Serial.Driver {
	case "mock":
		serialPort = hal.NewMockIC7300(cfg.RealCIVByte())
	case "real":
		serialPort = hal.NewRealSerialPort(cfg.Serial.Device, cfg.Serial.BaudRate)
	default:
		fmt.Fprintf(os.Stderr, "unsupported serial.driver: %q\n", cfg.Serial.Driver)
		os.Exit(1)
	}

	if *powerOn {
		if err := runPowerOn(serialPort, cfg.RealCIVByte()); err != nil {
			fmt.Fprintf(os.Stderr, "power-on failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if *powerOff {
		if err := runPowerOff(serialPort, cfg.RealCIVByte()); err != nil {
			fmt.Fprintf(os.Stderr, "power-off failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if *probeRadio {
		if err := runProbeRadio(serialPort, cfg.RealCIVByte()); err != nil {
			fmt.Fprintf(os.Stderr, "probe-radio failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	var audioEngine hal.AudioEngine
	switch cfg.Audio.Driver {
	case "mock":
		audioEngine = hal.NewMockAudioEngine()
	case "malgo":
		audioEngine = hal.NewMalgoAudioEngine(cfg.Audio.CaptureDevice, cfg.Audio.PlaybackDevice)
	case "none", "":
		audioEngine = hal.NullAudioEngine{}
	default:
		fmt.Fprintf(os.Stderr, "unsupported audio.driver: %q\n", cfg.Audio.Driver)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	bridge := server.NewBridge(cfg, logger, serialPort, audioEngine)
	if err := bridge.Start(ctx); err != nil {
		logger.Error("failed to start bridge", "err", err)
		os.Exit(1)
	}

	var adminSrv *http.Server
	if strings.TrimSpace(*adminAddr) != "" {
		adminSrv, err = startAdminServer(*adminAddr, bridge, logger)
		if err != nil {
			logger.Error("failed to start admin API", "err", err)
			bridge.Stop()
			os.Exit(1)
		}
	}

	var webSrv *http.Server
	if strings.TrimSpace(*webAddr) != "" && strings.TrimSpace(*webConfigPath) != "" && strings.TrimSpace(*cfgPath) != "" {
		webSrv, err = admin.Start(admin.Options{
			Addr:                 *webAddr,
			BridgeConfigPath:     *cfgPath,
			WebConfigPath:        *webConfigPath,
			ServiceName:          *serviceName,
			InitialAdminPassword: os.Getenv("ARCH_GATEWAY_ADMIN_PASSWORD"),
			Bridge:               bridge,
			Logger:               logger,
		})
		if err != nil {
			logger.Error("failed to start web console", "err", err)
			bridge.Stop()
			os.Exit(1)
		}
	} else if strings.TrimSpace(*webConfigPath) != "" && strings.TrimSpace(*webAddr) != "" {
		logger.Warn("web console disabled because -config path is empty")
	}

	<-ctx.Done()
	logger.Info("shutting down icom-lan-bridge...")
	if adminSrv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), time.Second)
		_ = adminSrv.Shutdown(shutCtx)
		shutCancel()
	}
	if webSrv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), time.Second)
		_ = webSrv.Shutdown(shutCtx)
		shutCancel()
	}
	bridge.Stop()
}

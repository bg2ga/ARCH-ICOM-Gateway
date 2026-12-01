package admin

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/server"
)

//go:embed assets/*
var assets embed.FS

type Options struct {
	Addr                 string
	BridgeConfigPath     string
	WebConfigPath        string
	ServiceName          string
	InitialAdminPassword string
	Bridge               *server.Bridge
	Logger               *slog.Logger
}

type Server struct {
	mu               sync.Mutex
	metricsMu        sync.Mutex
	hardwareMu       sync.Mutex
	hardwareAt       time.Time
	hardwareCache    HardwareInfo
	lastCPUTotal     uint64
	lastCPUIdle      uint64
	lastNetRx        uint64
	lastNetTx        uint64
	lastNetAt        time.Time
	cfg              *config.Config
	bridge           *server.Bridge
	logger           *slog.Logger
	addr             string
	bridgeConfigPath string
	webConfigPath    string
	serviceName      string
	auth             *Auth
	setupMu          sync.Mutex
	setupNonce       string
	setupExpiresAt   time.Time
	httpServer       *http.Server
}

func Start(opts Options) (*http.Server, error) {
	if opts.Bridge == nil {
		return nil, errors.New("bridge is required")
	}
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:8088"
	}
	if opts.ServiceName == "" {
		opts.ServiceName = "arch-icom-gateway.service"
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	auth, initialNote, err := LoadAuth(opts.WebConfigPath, opts.InitialAdminPassword)
	if err != nil {
		return nil, err
	}
	if initialNote != "" {
		opts.Logger.Warn("initial web admin password generated", "file", initialNote)
	}
	actualCfg, err := config.Load(opts.BridgeConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load bridge config for admin: %w", err)
	}
	s := &Server{
		cfg: actualCfg, bridge: opts.Bridge, logger: opts.Logger, addr: opts.Addr,
		bridgeConfigPath: opts.BridgeConfigPath, webConfigPath: opts.WebConfigPath,
		serviceName: opts.ServiceName, auth: auth,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/api/setup", s.handleSetup)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.authRequired(s.handleLogout))
	mux.HandleFunc("/api/status", s.authRequired(s.handleStatus))
	mux.HandleFunc("/api/config", s.authRequired(s.handleConfig))
	mux.HandleFunc("/api/update/status", s.handleUpdateStatus)
	mux.HandleFunc("/api/update/check", s.authRequired(s.handleUpdateCheck))
	mux.HandleFunc("/api/update/apply", s.authRequired(s.handleUpdateApply))
	mux.HandleFunc("/api/network/apply", s.authRequired(s.handleNetworkApply))
	mux.HandleFunc("/api/wifi/scan", s.authRequired(s.handleWifiScan))
	mux.HandleFunc("/api/wifi/connect", s.authRequired(s.handleWifiConnect))
	mux.HandleFunc("/api/system/hostname", s.authRequired(s.handleHostname))
	mux.HandleFunc("/api/system/password", s.authRequired(s.handlePassword))
	mux.HandleFunc("/api/system/restart", s.authRequired(s.handleRestart))
	mux.HandleFunc("/api/system/reboot", s.authRequired(s.handleReboot))
	mux.HandleFunc("/api/system/power/on", s.authRequired(s.handlePowerOn))
	mux.HandleFunc("/api/system/power/off", s.authRequired(s.handlePowerOff))
	mux.HandleFunc("/api/logs", s.authRequired(s.handleLogs))
	mux.HandleFunc("/", s.handleStatic)

	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	s.httpServer = srv
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			opts.Logger.Error("admin web server stopped", "err", err)
		}
	}()
	opts.Logger.Info("admin web console listening", "addr", ln.Addr().String(), "service", opts.ServiceName)
	return srv, nil
}

func (s *Server) ensureSetupCookie(w http.ResponseWriter, r *http.Request) {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupNonce == "" || time.Now().After(s.setupExpiresAt) {
		s.setupNonce = base64.RawURLEncoding.EncodeToString(randomBytes(24))
		s.setupExpiresAt = time.Now().Add(10 * time.Minute)
	}
	http.SetCookie(w, &http.Cookie{
		Name: setupCookie, Value: s.setupNonce, Path: "/", HttpOnly: true,
		Secure: requestIsHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: 600,
	})
}

func (s *Server) validSetupCookie(r *http.Request) bool {
	c, err := r.Cookie(setupCookie)
	if err != nil || c.Value == "" {
		return false
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupNonce == "" || time.Now().After(s.setupExpiresAt) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.setupNonce)) == 1
}

func (s *Server) clearSetupCookie(w http.ResponseWriter, r *http.Request) {
	s.setupMu.Lock()
	s.setupNonce = ""
	s.setupExpiresAt = time.Time{}
	s.setupMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: setupCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: requestIsHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
}

func (s *Server) authRequired(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, sess, ok := s.auth.Lookup(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "请先登录")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-CSRF-Token") != sess.CSRF {
				writeErr(w, http.StatusForbidden, "安全校验失败，请刷新页面")
				return
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey(token), sess))
		next(w, r)
	}
}

type ctxKey string

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": s.serviceName})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, sess, ok := s.auth.Lookup(r); ok {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": sess.Username, "csrf": sess.CSRF})
		return
	}
	needsSetup := s.auth.NeedsSetup()
	if needsSetup {
		s.ensureSetupCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": false, "needs_setup": needsSetup})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !isPrivateClient(clientIP(r)) {
		writeErr(w, http.StatusForbidden, "首次设置只能从局域网或 VPN 内完成")
		return
	}
	if !s.validSetupCookie(r) {
		writeErr(w, http.StatusForbidden, "首次设置窗口已失效，请刷新页面后重试")
		return
	}
	s.mu.Lock()
	current := *s.cfg
	s.mu.Unlock()
	next := current
	next.Auth.Username = strings.TrimSpace(req.Username)
	next.Auth.Password = req.Password
	if err := next.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "首次设置的密码必须同时适用于网关连接："+err.Error())
		return
	}
	if err := saveBridgeConfig(s.bridgeConfigPath, &next); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存网关连接密码失败："+err.Error())
		return
	}
	token, sess, err := s.auth.Setup(req.Username, req.Password, clientIP(r))
	if err != nil {
		_ = saveBridgeConfig(s.bridgeConfigPath, &current)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	s.cfg = &next
	s.mu.Unlock()
	s.bridge.SetGatewayCredentials(next.Auth.Username, next.Auth.Password)
	s.auth.SetCookie(w, r, token)
	s.clearSetupCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": sess.Username, "csrf": sess.CSRF})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	token, sess, err := s.auth.Login(req.Username, req.Password, clientIP(r))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	s.auth.SetCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": sess.Username, "csrf": sess.CSRF})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	token, _, _ := s.auth.Lookup(r)
	if token != "" {
		s.auth.Logout(token)
	}
	s.auth.ClearCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.collectStatus())
}

type configPayload struct {
	BindAddr     string `json:"bind_addr"`
	ControlPort  int    `json:"control_port"`
	SerialPort   int    `json:"serial_port"`
	AudioPort    int    `json:"audio_port"`
	AuthUsername string `json:"auth_username"`
	AuthPassword string `json:"auth_password"`

	EmulatedModel     string `json:"emulated_model"`
	EmulatedCIVAddr   string `json:"emulated_civ_addr"`
	RealCIVAddr       string `json:"real_civ_addr"`
	MACAddress        string `json:"mac_address"`
	ConnectionType    string `json:"connection_type"`
	BaudRate          int    `json:"baud_rate"`
	EnableMK2Shim     bool   `json:"enable_mk2_shim"`
	SpectrumMode      string `json:"spectrum_mode"`
	SpectrumInterpFPS int    `json:"spectrum_interp_fps"`
	TXEnabled         bool   `json:"tx_enabled"`

	SerialDriver        string `json:"serial_driver"`
	SerialDevice        string `json:"serial_device"`
	SerialBaudRate      int    `json:"serial_baud_rate"`
	ReconnectIntervalMs int    `json:"reconnect_interval_ms"`

	AudioDriver    string `json:"audio_driver"`
	CaptureDevice  string `json:"capture_device"`
	PlaybackDevice string `json:"playback_device"`
	JitterBufferMs int    `json:"jitter_buffer_ms"`
	LogLevel       string `json:"log_level"`

	AdminUsername string `json:"admin_username"`
	AdminPassword string `json:"admin_password"`
	ConfirmTX     bool   `json:"confirm_tx"`
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		cfg := *s.cfg
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, configToPayload(cfg, s.auth.Username()))
	case http.MethodPut:
		var req configPayload
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.mu.Lock()
		current := *s.cfg
		s.mu.Unlock()
		if req.ControlPort < 1 || req.ControlPort > 65535 || req.SerialPort < 1 || req.SerialPort > 65535 || req.AudioPort < 1 || req.AudioPort > 65535 {
			writeErr(w, http.StatusBadRequest, "端口必须在 1～65535 之间")
			return
		}
		if req.ControlPort == req.SerialPort || req.ControlPort == req.AudioPort || req.SerialPort == req.AudioPort {
			writeErr(w, http.StatusBadRequest, "三个 UDP 端口必须互不相同")
			return
		}
		if req.TXEnabled && !req.ConfirmTX {
			writeErr(w, http.StatusBadRequest, "开启发射前必须确认假负载和电台 TX Time-out Timer")
			return
		}
		if req.AuthUsername == "" || req.AuthPassword != "" && len(req.AuthPassword) > 16 {
			writeErr(w, http.StatusBadRequest, "网关登录用户名不能为空，密码最多 16 个字符")
			return
		}
		next := current
		next.BindAddr = strings.TrimSpace(req.BindAddr)
		next.ControlPort = uint16(req.ControlPort)
		next.SerialPort = uint16(req.SerialPort)
		next.AudioPort = uint16(req.AudioPort)
		next.Auth.Username = strings.TrimSpace(req.AuthUsername)
		if req.AuthPassword != "" {
			next.Auth.Password = req.AuthPassword
		}
		next.Radio.EmulatedModel = strings.TrimSpace(req.EmulatedModel)
		next.Radio.EmulatedCIVAddr = strings.TrimSpace(req.EmulatedCIVAddr)
		next.Radio.RealCIVAddr = strings.TrimSpace(req.RealCIVAddr)
		next.Radio.MACAddress = strings.TrimSpace(req.MACAddress)
		next.Radio.ConnectionType = strings.TrimSpace(req.ConnectionType)
		next.Radio.BaudRate = uint32(req.BaudRate)
		next.Radio.EnableMK2Shim = req.EnableMK2Shim
		next.Radio.SpectrumMode = strings.TrimSpace(req.SpectrumMode)
		next.Radio.SpectrumInterpFPS = req.SpectrumInterpFPS
		next.Radio.TXEnabled = req.TXEnabled
		next.Serial.Driver = strings.TrimSpace(req.SerialDriver)
		next.Serial.Device = strings.TrimSpace(req.SerialDevice)
		next.Serial.BaudRate = req.SerialBaudRate
		next.Serial.ReconnectIntervalMs = req.ReconnectIntervalMs
		next.Audio.Driver = strings.TrimSpace(req.AudioDriver)
		next.Audio.CaptureDevice = strings.TrimSpace(req.CaptureDevice)
		next.Audio.PlaybackDevice = strings.TrimSpace(req.PlaybackDevice)
		next.Audio.JitterBufferMs = req.JitterBufferMs
		if next.Serial.Driver == "mock" {
			next.Audio.Driver = "mock"
			next.Audio.CaptureDevice = ""
			next.Audio.PlaybackDevice = ""
		}
		next.LogLevel = strings.TrimSpace(req.LogLevel)
		if next.BindAddr == "" {
			next.BindAddr = "0.0.0.0"
		}
		if err := next.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(req.AdminUsername) != "" || req.AdminPassword != "" {
			writeErr(w, http.StatusBadRequest, "管理员凭据请在“系统 → 修改登录密码”中单独修改")
			return
		}
		if err := saveBridgeConfig(s.bridgeConfigPath, &next); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.mu.Lock()
		s.cfg = &next
		s.mu.Unlock()
		if err := restartService(s.serviceName); err != nil {
			s.mu.Lock()
			s.cfg = &current
			s.mu.Unlock()
			_ = saveBridgeConfig(s.bridgeConfigPath, &current)
			writeErr(w, http.StatusServiceUnavailable, "配置已回滚：网关服务重启失败: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restarting": true, "message": "配置已保存，网关服务正在重启"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func configToPayload(cfg config.Config, adminUser string) configPayload {
	return configPayload{
		BindAddr: cfg.BindAddr, ControlPort: int(cfg.ControlPort), SerialPort: int(cfg.SerialPort), AudioPort: int(cfg.AudioPort),
		AuthUsername: cfg.Auth.Username, AuthPassword: cfg.Auth.Password, EmulatedModel: cfg.Radio.EmulatedModel, EmulatedCIVAddr: cfg.Radio.EmulatedCIVAddr,
		RealCIVAddr: cfg.Radio.RealCIVAddr, MACAddress: cfg.Radio.MACAddress, ConnectionType: cfg.Radio.ConnectionType,
		BaudRate: int(cfg.Radio.BaudRate), EnableMK2Shim: cfg.Radio.EnableMK2Shim, SpectrumMode: cfg.Radio.SpectrumMode,
		SpectrumInterpFPS: cfg.Radio.SpectrumInterpFPS, TXEnabled: cfg.Radio.TXEnabled, SerialDriver: cfg.Serial.Driver,
		SerialDevice: cfg.Serial.Device, SerialBaudRate: cfg.Serial.BaudRate, ReconnectIntervalMs: cfg.Serial.ReconnectIntervalMs,
		AudioDriver: cfg.Audio.Driver, CaptureDevice: cfg.Audio.CaptureDevice, PlaybackDevice: cfg.Audio.PlaybackDevice,
		JitterBufferMs: cfg.Audio.JitterBufferMs, LogLevel: cfg.LogLevel, AdminUsername: adminUser,
	}
}

func (s *Server) handleNetworkApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req NetworkApplyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := applyNetwork(req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "网络参数已写入，连接将在 1 秒内生效"})
}

func (s *Server) handleWifiScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"networks": scanWifi(r.Method == http.MethodPost)})
}

func (s *Server) handleWifiConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		SSID     string `json:"ssid"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := connectWifi(req.SSID, req.Password); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "WiFi 连接命令已提交"})
}

func (s *Server) handleHostname(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Hostname string `json:"hostname"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := setHostname(req.Hostname); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "主机名已更新"})
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
		ConfirmPassword string `json:"confirm_password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.NewPassword != req.ConfirmPassword {
		writeErr(w, http.StatusBadRequest, "两次输入的新密码不一致")
		return
	}
	token, sess, err := s.auth.ChangePassword(req.CurrentPassword, req.NewPassword)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auth.SetCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "登录密码已修改", "username": sess.Username, "csrf": sess.CSRF})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := restartService(s.serviceName); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "网关服务重启失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "网关服务正在重启"})
}

func (s *Server) handleReboot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	scheduleReboot()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "树莓派将在 1 秒后重启"})
}

func (s *Server) handlePowerOn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := s.bridge.PowerOn(); err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	time.Sleep(4 * time.Second)
	if !s.bridge.Snapshot().RadioPoweredOn {
		writeErr(w, http.StatusServiceUnavailable, "开机命令已发送，但电台未响应。请检查电台电源和远程开机设置。")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "电台已开机响应"})
}

func (s *Server) handlePowerOff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err := s.bridge.PowerOff(); err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	time.Sleep(4 * time.Second)
	if s.bridge.Snapshot().RadioPoweredOn {
		writeErr(w, http.StatusServiceUnavailable, "关机命令已发送，但电台仍在响应。请在电台设置中把 Power OFF Setting (for Remote Control) 设为 Standby/Shutdown。不同机型菜单名称可能不同。")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "电台已关机"})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	unit := r.URL.Query().Get("unit")
	switch unit {
	case "", s.serviceName:
		unit = s.serviceName
	case "openwebrx.service", "arch-tv.service", "nginx.service":
	default:
		writeErr(w, http.StatusBadRequest, "不允许读取该服务日志")
		return
	}
	lines := 150
	if v, err := strconv.Atoi(r.URL.Query().Get("lines")); err == nil {
		lines = v
	}
	text, err := serviceLogs(unit, lines)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"unit": unit, "text": text})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "assets/index.html"
	} else if !strings.HasPrefix(path, "assets/") {
		path = "assets/" + path
	}
	f, err := assets.Open(path)
	if err != nil {
		path = "assets/index.html"
		f, err = assets.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	data, err := io.ReadAll(f)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), bytes.NewReader(data))
}

func saveBridgeConfig(path string, cfg *config.Config) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".arch-icom-gateway-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("请求数据无效: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func isPrivateClient(value string) bool {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return true
	}
	return false
}

func clientIP(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
		return v
	}
	if v := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); v != "" {
		return v
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

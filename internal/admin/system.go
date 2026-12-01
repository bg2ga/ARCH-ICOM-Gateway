package admin

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/server"
)

type InterfaceInfo struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	State      string   `json:"state"`
	Connection string   `json:"connection"`
	Addresses  []string `json:"addresses"`
	Gateway    string   `json:"gateway"`
	DNS        []string `json:"dns"`
	MAC        string   `json:"mac"`
}

type WifiNetwork struct {
	SSID     string `json:"ssid"`
	Signal   int    `json:"signal"`
	Security string `json:"security"`
}

type SystemInfo struct {
	Hostname      string  `json:"hostname"`
	Model         string  `json:"model"`
	OS            string  `json:"os"`
	Uptime        int64   `json:"uptime_seconds"`
	CPUTemp       float64 `json:"cpu_temp_c"`
	CPUUsage      float64 `json:"cpu_usage_percent"`
	Load1         float64 `json:"load1"`
	Memory        string  `json:"memory"`
	MemoryPercent float64 `json:"memory_percent"`
	Disk          string  `json:"disk"`
	DiskPercent   float64 `json:"disk_percent"`
	NetRxBps      float64 `json:"net_rx_bps"`
	NetTxBps      float64 `json:"net_tx_bps"`
	Processes     int     `json:"processes"`
}

type DetectedRadioInfo struct {
	Present    bool   `json:"present"`
	Model      string `json:"model"`
	Device     string `json:"device"`
	Serial     string `json:"serial"`
	Vendor     string `json:"vendor"`
	Audio      bool   `json:"audio"`
	Known      bool   `json:"known"`
	Confidence string `json:"confidence"`
	Message    string `json:"message"`
}

type HardwareInfo struct {
	SerialDevices       []string                `json:"serial_devices"`
	CaptureDevices      []hal.AudioDeviceOption `json:"capture_devices"`
	PlaybackDevices     []hal.AudioDeviceOption `json:"playback_devices"`
	RecommendedSerial   string                  `json:"recommended_serial"`
	RecommendedCapture  string                  `json:"recommended_capture"`
	RecommendedPlayback string                  `json:"recommended_playback"`
}

type GatewayStatus struct {
	System         SystemInfo            `json:"system"`
	Network        []InterfaceInfo       `json:"network"`
	Wifi           []WifiNetwork         `json:"wifi"`
	Devices        []DeviceInfo          `json:"devices"`
	DetectedRadio  DetectedRadioInfo     `json:"detected_radio"`
	Hardware       HardwareInfo          `json:"hardware"`
	Bridge         server.StatusSnapshot `json:"bridge"`
	Service        string                `json:"service"`
	SerialDriver   string                `json:"serial_driver"`
	AudioDriver    string                `json:"audio_driver"`
	AppVersion     string                `json:"app_version"`
	AppVersionCode string                `json:"app_version_code"`
	Ports          PortsInfo             `json:"ports"`
}

type DeviceInfo struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

type PortsInfo struct {
	Control int `json:"control"`
	Serial  int `json:"serial"`
	Audio   int `json:"audio"`
}

type NetworkApplyRequest struct {
	Interface string   `json:"interface"`
	Method    string   `json:"method"`
	Address   string   `json:"address"`
	Prefix    int      `json:"prefix"`
	Gateway   string   `json:"gateway"`
	DNS       []string `json:"dns"`
}

func (s *Server) collectStatus() GatewayStatus {
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()
	bridgeStatus := s.bridge.Snapshot()
	bridgeStatus.ClientName = normalizeClientName(bridgeStatus.ClientName)
	return GatewayStatus{
		System:         s.collectSystemInfo(),
		Network:        collectInterfaces(),
		Wifi:           scanWifi(false),
		Devices:        collectDevices(),
		DetectedRadio:  detectRadioUSB(),
		Hardware:       s.hardwareSnapshot(),
		Bridge:         bridgeStatus,
		Service:        serviceState(s.serviceName),
		SerialDriver:   cfg.Serial.Driver,
		AudioDriver:    cfg.Audio.Driver,
		AppVersion:     BuildVersion,
		AppVersionCode: BuildVersionCode,
		Ports: PortsInfo{
			Control: int(cfg.ControlPort),
			Serial:  int(cfg.SerialPort),
			Audio:   int(cfg.AudioPort),
		},
	}
}

func (s *Server) hardwareSnapshot() HardwareInfo {
	s.hardwareMu.Lock()
	defer s.hardwareMu.Unlock()
	if time.Since(s.hardwareAt) < 2*time.Second {
		return s.hardwareCache
	}
	serial := hal.DiscoverSerialDevices()
	capture, playback, _ := hal.ListAudioDeviceOptions()
	hw := HardwareInfo{
		SerialDevices:       serial,
		CaptureDevices:      capture,
		PlaybackDevices:     playback,
		RecommendedSerial:   firstOrEmpty(serial),
		RecommendedCapture:  recommendedAudioUID(capture),
		RecommendedPlayback: recommendedAudioUID(playback),
	}
	s.hardwareCache = hw
	s.hardwareAt = time.Now()
	return hw
}

func recommendedAudioUID(devices []hal.AudioDeviceOption) string {
	for _, d := range devices {
		if hal.IsLikelyUSBAudio(d.Name) {
			return d.UID
		}
	}
	return ""
}

func firstOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (s *Server) collectSystemInfo() SystemInfo {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	host, _ := os.Hostname()
	model := firstNonEmpty(strings.TrimRight(readText("/proc/device-tree/model"), "\x00"), "Raspberry Pi")
	osName := "Linux"
	for _, line := range strings.Split(readText("/etc/os-release"), "\n") {
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			osName = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), "\"")
			break
		}
	}
	var uptime int64
	if f := strings.Fields(readText("/proc/uptime")); len(f) > 0 {
		if v, err := strconv.ParseFloat(f[0], 64); err == nil {
			uptime = int64(v)
		}
	}
	var load1 float64
	if f := strings.Fields(readText("/proc/loadavg")); len(f) > 0 {
		load1, _ = strconv.ParseFloat(f[0], 64)
	}
	var memTotal, memAvail uint64
	for _, line := range strings.Split(readText("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(f[1], 10, 64)
		switch strings.TrimSuffix(f[0], ":") {
		case "MemTotal":
			memTotal = v
		case "MemAvailable":
			memAvail = v
		}
	}
	var fs syscall.Statfs_t
	_ = syscall.Statfs("/", &fs)
	diskTotal := fs.Blocks * uint64(fs.Bsize)
	diskFree := fs.Bavail * uint64(fs.Bsize)
	cpuUsage := 0.0
	if total, idle, ok := readCPUTimes(); ok {
		if s.lastCPUTotal > 0 && total > s.lastCPUTotal {
			dt := float64(total - s.lastCPUTotal)
			di := float64(idle - s.lastCPUIdle)
			cpuUsage = (1 - di/dt) * 100
			if cpuUsage < 0 {
				cpuUsage = 0
			}
			if cpuUsage > 100 {
				cpuUsage = 100
			}
		}
		s.lastCPUTotal, s.lastCPUIdle = total, idle
	}
	rx, tx := readNetworkBytes()
	now := time.Now()
	var rxRate, txRate float64
	if !s.lastNetAt.IsZero() && now.After(s.lastNetAt) {
		dt := now.Sub(s.lastNetAt).Seconds()
		if rx >= s.lastNetRx {
			rxRate = float64(rx-s.lastNetRx) / dt
		}
		if tx >= s.lastNetTx {
			txRate = float64(tx-s.lastNetTx) / dt
		}
	}
	s.lastNetRx, s.lastNetTx, s.lastNetAt = rx, tx, now
	processes := 0
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, e := range entries {
			if e.IsDir() && len(e.Name()) > 0 && e.Name()[0] >= '0' && e.Name()[0] <= '9' {
				processes++
			}
		}
	}
	memPct, diskPct := 0.0, 0.0
	if memTotal > 0 {
		memPct = 100 * float64(memTotal-memAvail) / float64(memTotal)
	}
	if diskTotal > 0 {
		diskPct = 100 * float64(diskTotal-diskFree) / float64(diskTotal)
	}
	return SystemInfo{
		Hostname: host, Model: strings.TrimSpace(model), OS: osName, Uptime: uptime,
		CPUTemp: cpuTemperature(), CPUUsage: cpuUsage, Load1: load1,
		Memory:        fmt.Sprintf("%.1f / %.1f GB", float64(memTotal-memAvail)/1048576, float64(memTotal)/1048576),
		MemoryPercent: memPct,
		Disk:          fmt.Sprintf("%.1f / %.1f GB", float64(diskTotal-diskFree)/1073741824, float64(diskTotal)/1073741824),
		DiskPercent:   diskPct, NetRxBps: rxRate, NetTxBps: txRate, Processes: processes,
	}
}

func readCPUTimes() (total, idle uint64, ok bool) {
	first := strings.Split(strings.TrimSpace(readText("/proc/stat")), "\n")[0]
	f := strings.Fields(first)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, false
	}
	for i, v := range f[1:] {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		total += n
		if i == 3 || i == 4 {
			idle += n
		}
	}
	return total, idle, true
}

func readNetworkBytes() (rx, tx uint64) {
	for _, line := range strings.Split(readText("/proc/net/dev"), "\n") {
		left, right, found := strings.Cut(line, ":")
		if !found || strings.TrimSpace(left) == "lo" {
			continue
		}
		f := strings.Fields(right)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	return rx, tx
}

var radioModelRE = regexp.MustCompile(`(?i)IC[\s_-]?(\d{3,4})(?:\s*[-_]?\s*(MK2|MKII))?`)
var supportedRadioModels = map[string]bool{
	"IC-705": true, "IC-7100": true, "IC-7200": true, "IC-7300": true,
	"IC-7300MK2": true, "IC-7410": true, "IC-7600": true, "IC-7610": true,
	"IC-7700": true, "IC-7760": true, "IC-7800": true, "IC-7850": true,
	"IC-7851": true, "IC-905": true, "IC-9100": true, "IC-9700": true,
}

func normalizeRadioModel(s string) string {
	m := radioModelRE.FindStringSubmatch(strings.ToUpper(s))
	if len(m) == 0 {
		return ""
	}
	model := "IC-" + m[1]
	if len(m) > 2 {
		suffix := strings.ToUpper(strings.ReplaceAll(m[2], " ", ""))
		if suffix == "MKII" {
			suffix = "MK2"
		}
		model += suffix
	}
	return model
}

func udevProperties(device string) map[string]string {
	out := map[string]string{}
	cmd := exec.Command("udevadm", "info", "-q", "property", "-n", device)
	b, err := cmd.Output()
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func detectRadioUSB() DetectedRadioInfo {
	info := DetectedRadioInfo{}
	serials := hal.DiscoverSerialDevices()
	audioCards := readText("/proc/asound/cards")
	audio := strings.Contains(audioCards, "USB-Audio") && strings.Contains(audioCards, "CODEC")
	if len(serials) > 0 {
		info.Present = true
		info.Device = serials[0]
		props := udevProperties(serials[0])
		hay := strings.Join([]string{props["ID_SERIAL"], props["ID_MODEL"], props["ID_VENDOR"], props["ID_SERIAL_SHORT"]}, " ")
		info.Serial = props["ID_SERIAL"]
		info.Vendor = firstNonEmpty(props["ID_VENDOR_FROM_DATABASE"], props["ID_VENDOR"])
		info.Model = normalizeRadioModel(hay)
	}
	info.Audio = audio
	if info.Model == "" && audio {
		info.Present = true
	}
	info.Known = supportedRadioModels[info.Model]
	if info.Model != "" {
		info.Confidence = "high"
		info.Message = "已自动识别 " + info.Model
	} else if info.Present {
		info.Confidence = "low"
		info.Message = "检测到 USB 电台接口，但未能从 USB 描述符识别型号；请在电台网关中选择连接档案。"
	} else {
		info.Message = "未检测到 USB 电台"
	}
	return info
}

func normalizeClientName(name string) string {
	name = strings.TrimSpace(strings.ToValidUTF8(name, ""))
	if name == "" {
		return ""
	}
	upper := strings.ToUpper(name)
	switch {
	case strings.Contains(upper, "HYTERA") || strings.Contains(name, "海能达"):
		return "ARCH-ICOM海能达"
	case strings.Contains(name, "高级"):
		return "ARCH ICOM高级版"
	case strings.Contains(name, "基础"):
		return "ARCH-ICOM基础版"
	case strings.Contains(upper, "RS-BA1") || strings.Contains(upper, "RSBA1"):
		return "RS-BA1"
	case strings.Contains(upper, "ARCH ICOM"):
		return "ARCH ICOM"
	default:
		return name
	}
}

func collectInterfaces() []InterfaceInfo {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	gateways := defaultGateways()
	dns := readDNS()
	var out []InterfaceInfo
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs := make([]string, 0, 2)
		ifaceAddrs, _ := iface.Addrs()
		for _, addr := range ifaceAddrs {
			if ip, _, ok := strings.Cut(addr.String(), "/"); ok && !strings.HasPrefix(ip, "fe80:") {
				addrs = append(addrs, addr.String())
			}
		}
		kind := "ethernet"
		if strings.HasPrefix(iface.Name, "wlan") || strings.HasPrefix(iface.Name, "wlp") {
			kind = "wifi"
		}
		conn := nmcliValue(iface.Name, "GENERAL.CONNECTION")
		out = append(out, InterfaceInfo{
			Name: iface.Name, Type: kind, State: nmcliValue(iface.Name, "GENERAL.STATE"), Connection: conn,
			Addresses: addrs, Gateway: gateways[iface.Name], DNS: dns[iface.Name], MAC: iface.HardwareAddr.String(),
		})
	}
	return out
}

func collectDevices() []DeviceInfo {
	var out []DeviceInfo
	for _, pattern := range []string{"/dev/ttyUSB*", "/dev/ttyACM*"} {
		paths, _ := filepath.Glob(pattern)
		for _, p := range paths {
			detail := "USB serial"
			if props := udevProperties(p); props["ID_SERIAL"] != "" {
				detail = props["ID_SERIAL"]
			}
			if data := readText("/sys/class/tty/" + filepath.Base(p) + "/device/uevent"); data != "" {
				for _, line := range strings.Split(data, "\n") {
					if strings.HasPrefix(line, "PRODUCT=") || strings.HasPrefix(line, "DEVTYPE=") {
						detail = strings.TrimSpace(line)
					}
				}
			}
			out = append(out, DeviceInfo{Kind: "serial", Name: p, Detail: detail})
		}
	}
	for _, line := range strings.Split(readText("/proc/asound/cards"), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "[") && strings.Contains(line, "USB-Audio") {
			out = append(out, DeviceInfo{Kind: "audio", Name: line, Detail: "ALSA USB Audio"})
		}
	}
	return out
}

func cpuTemperature() float64 {
	paths, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/temp")
	var max float64
	for _, p := range paths {
		if f, err := strconv.ParseFloat(strings.TrimSpace(readText(p)), 64); err == nil {
			f /= 1000
			if f > max {
				max = f
			}
		}
	}
	return max
}

func readText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func defaultGateways() map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(readText("/proc/net/route"), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		v, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil {
			continue
		}
		ip := make(net.IP, 4)
		binary.LittleEndian.PutUint32(ip, uint32(v))
		out[f[0]] = ip.String()
	}
	return out
}

func readDNS() map[string][]string {
	var all []string
	for _, line := range strings.Split(readText("/etc/resolv.conf"), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "nameserver" {
			all = append(all, f[1])
		}
	}
	out := map[string][]string{}
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback == 0 && iface.Flags&net.FlagUp != 0 {
			out[iface.Name] = all
		}
	}
	return out
}

func nmcliValue(device, field string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", field, "device", "show", device).Output()
	if err != nil {
		return ""
	}
	prefix := field + ":"
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func scanWifi(rescan bool) []WifiNetwork {
	if rescan {
		_ = runPrivileged("nmcli", "device", "wifi", "rescan")
		time.Sleep(1200 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "SSID,SIGNAL,SECURITY", "device", "wifi", "list", "--rescan", "no").Output()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var result []WifiNetwork
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) < 3 || parts[0] == "" || parts[0] == "--" {
			continue
		}
		signal, _ := strconv.Atoi(parts[1])
		if seen[parts[0]] {
			continue
		}
		seen[parts[0]] = true
		result = append(result, WifiNetwork{SSID: unescapeNmcli(parts[0]), Signal: signal, Security: unescapeNmcli(parts[2])})
	}
	return result
}

func unescapeNmcli(s string) string {
	replacer := strings.NewReplacer(`\:`, ":", `\\`, `\`)
	return replacer.Replace(s)
}

func applyNetwork(req NetworkApplyRequest) error {
	if !validInterface(req.Interface) {
		return errors.New("无效的网络接口")
	}
	if req.Method != "auto" && req.Method != "static" {
		return errors.New("网络模式必须是自动或静态")
	}
	conn := nmcliValue(req.Interface, "GENERAL.CONNECTION")
	if conn == "" || conn == "--" {
		return errors.New("该接口没有可编辑的 NetworkManager 连接")
	}
	args := []string{"connection", "modify", conn}
	if req.Method == "auto" {
		args = append(args, "ipv4.method", "auto", "ipv4.addresses", "", "ipv4.gateway", "", "ipv4.dns", "", "ipv4.ignore-auto-dns", "no")
	} else {
		if net.ParseIP(req.Address) == nil {
			return errors.New("静态 IPv4 地址无效")
		}
		if req.Prefix < 1 || req.Prefix > 32 {
			return errors.New("子网前缀必须在 1～32 之间")
		}
		if req.Gateway != "" && net.ParseIP(req.Gateway) == nil {
			return errors.New("网关地址无效")
		}
		dns := make([]string, 0, len(req.DNS))
		for _, d := range req.DNS {
			d = strings.TrimSpace(d)
			if d == "" {
				continue
			}
			if net.ParseIP(d) == nil {
				return fmt.Errorf("DNS 地址无效: %s", d)
			}
			dns = append(dns, d)
		}
		args = append(args, "ipv4.method", "manual", "ipv4.addresses", fmt.Sprintf("%s/%d", req.Address, req.Prefix), "ipv4.gateway", req.Gateway, "ipv4.dns", strings.Join(dns, " "), "ipv4.ignore-auto-dns", "yes")
	}
	if err := runPrivileged(append([]string{"nmcli"}, args...)...); err != nil {
		return err
	}
	go func() {
		time.Sleep(700 * time.Millisecond)
		_ = runPrivileged("nmcli", "connection", "up", conn)
	}()
	return nil
}

func connectWifi(ssid, password string) error {
	ssid = strings.TrimSpace(ssid)
	if ssid == "" || len(ssid) > 128 {
		return errors.New("WiFi 名称无效")
	}
	args := []string{"device", "wifi", "connect", ssid}
	if password != "" {
		args = append(args, "password", password)
	}
	return runPrivileged(append([]string{"nmcli"}, args...)...)
}

func setHostname(name string) error {
	name = strings.TrimSpace(name)
	if !validHostname(name) {
		return errors.New("主机名只能包含字母、数字和连字符，且不能以连字符开头或结尾")
	}
	return runPrivileged("hostnamectl", "set-hostname", name)
}

func serviceState(unit string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "is-active", unit).Output()
	if err != nil && len(out) == 0 {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func serviceLogs(unit string, lines int) (string, error) {
	if lines < 20 || lines > 500 {
		lines = 150
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(lines), "--no-pager", "--output=short-iso").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("读取日志失败: %w", err)
	}
	return string(out), nil
}

func runPrivileged(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sudo", append([]string{"-n"}, args...)...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

func restartService(unit string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sudo", "-n", "/usr/local/sbin/arch-icom-gateway-restart", unit).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

func scheduleReboot() {
	go func() {
		time.Sleep(800 * time.Millisecond)
		_ = runPrivileged("reboot")
	}()
}

func validInterface(name string) bool {
	if name == "" || len(name) > 32 || strings.ContainsAny(name, " \t\r\n/:") {
		return false
	}
	iface, err := net.InterfaceByName(name)
	return err == nil && iface.Flags&net.FlagLoopback == 0
}

func validHostname(name string) bool {
	if len(name) < 1 || len(name) > 63 {
		return false
	}
	for i, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if r == '-' && i != 0 && i != len(name)-1 {
			continue
		}
		return false
	}
	return true
}

var _ = json.Marshal

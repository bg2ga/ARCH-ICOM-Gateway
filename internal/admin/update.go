package admin

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	updateManifestURL = "https://hljrsa.cn:50113/releases/ota/arch-icom-gateway-version.json"
	updateHelperPath  = "/usr/local/sbin/arch-icom-gateway-update"
)

type updateManifest struct {
	VersionCode int    `json:"versionCode"`
	VersionName string `json:"versionName"`
	APKURL      string `json:"apkUrl"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	Notes       string `json:"notes"`
	PublishedAt string `json:"publishedAt"`
}

type updateStatus struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Installed string `json:"installed"`
	Message   string `json:"message,omitempty"`
}

type UpdateInfo struct {
	Current         string `json:"current"`
	CurrentCode     int    `json:"current_code"`
	Latest          string `json:"latest"`
	LatestCode      int    `json:"latest_code"`
	UpdateAvailable bool   `json:"update_available"`
	DownloadURL     string `json:"download_url"`
	SHA256          string `json:"sha256"`
	Size            int64  `json:"size"`
	Notes           string `json:"notes"`
	PublishedAt     string `json:"published_at"`
	Error           string `json:"error,omitempty"`
}

func currentVersionCode() int {
	v, _ := strconv.Atoi(strings.TrimSpace(BuildVersionCode))
	return v
}

func validateReleaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() != "hljrsa.cn" || !strings.HasPrefix(u.Path, "/releases/") {
		return fmt.Errorf("invalid release URL")
	}
	return nil
}

func validSHA256(raw string) bool {
	raw = strings.TrimSpace(raw)
	if len(raw) != 64 {
		return false
	}
	_, err := hex.DecodeString(raw)
	return err == nil
}

func updateHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.Hostname() != "hljrsa.cn" {
				return fmt.Errorf("update redirect rejected")
			}
			return nil
		},
	}
}

func readUpdateStatus() updateStatus {
	status := updateStatus{Status: "idle", Version: BuildVersion}
	if raw, err := os.ReadFile("/run/arch-icom-gateway-update.status"); err == nil {
		status.Status = strings.TrimSpace(string(raw))
	}
	if raw, err := os.ReadFile("/opt/arch-icom-gateway/VERSION"); err == nil {
		status.Installed = strings.TrimSpace(string(raw))
	}
	if status.Status == "" {
		status.Status = "idle"
	}
	return status
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st := readUpdateStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "status": st.Status, "version": st.Version, "installed": st.Installed,
	})
}

func fetchUpdateInfo(ctx context.Context) UpdateInfo {
	info := UpdateInfo{Current: BuildVersion, CurrentCode: currentVersionCode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateManifestURL, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	req.Header.Set("User-Agent", "ARCH-ICOM-Gateway/"+BuildVersion)
	client := updateHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		info.Error = "无法连接更新服务器: " + err.Error()
		return info
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		info.Error = fmt.Sprintf("更新服务器返回 HTTP %d", resp.StatusCode)
		return info
	}
	var m updateManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		info.Error = "更新清单格式错误: " + err.Error()
		return info
	}
	if strings.TrimSpace(m.VersionName) == "" || !validSHA256(m.SHA256) || m.Size < 0 {
		info.Error = "更新清单缺少有效的版本、SHA256 或大小"
		return info
	}
	if err := validateReleaseURL(m.APKURL); err != nil {
		info.Error = "更新清单下载地址不在允许的 HTTPS 发布域内"
		return info
	}
	info.Latest = m.VersionName
	info.LatestCode = m.VersionCode
	info.DownloadURL = m.APKURL
	info.SHA256 = m.SHA256
	info.Size = m.Size
	info.Notes = m.Notes
	info.PublishedAt = m.PublishedAt
	info.UpdateAvailable = m.VersionCode > info.CurrentCode || (m.VersionCode == 0 && versionNewer(m.VersionName, info.Current))
	return info
}

func versionNewer(latest, current string) bool {
	parse := func(v string) []int {
		parts := strings.FieldsFunc(strings.TrimPrefix(strings.TrimSpace(v), "v"), func(r rune) bool { return r == '.' || r == '-' || r == '_' })
		out := make([]int, 0, len(parts))
		for _, p := range parts {
			n, _ := strconv.Atoi(p)
			out = append(out, n)
		}
		return out
	}
	a, b := parse(latest), parse(current)
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x > y
		}
	}
	return false
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, fetchUpdateInfo(r.Context()))
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	info := fetchUpdateInfo(r.Context())
	if info.Error != "" {
		writeErr(w, http.StatusServiceUnavailable, info.Error)
		return
	}
	if !info.UpdateAvailable {
		writeErr(w, http.StatusBadRequest, "当前已经是最新版本")
		return
	}
	if err := validateReleaseURL(info.DownloadURL); err != nil || !validSHA256(info.SHA256) {
		writeErr(w, http.StatusBadGateway, "更新清单下载地址或 SHA256 无效")
		return
	}
	if _, err := exec.LookPath(updateHelperPath); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "更新助手未安装，请重新执行一键安装")
		return
	}
	cmd := exec.Command("sudo", "-n", updateHelperPath, info.Latest, info.DownloadURL, info.SHA256)
	if err := cmd.Start(); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "启动更新助手失败: "+err.Error())
		return
	}
	go func() { _ = cmd.Wait() }()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "更新已在后台启动，网关会在完成后自动重启"})
}

package admin

import (
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ic7300-lan-bridge/internal/config"
	"ic7300-lan-bridge/internal/hal"
	"ic7300-lan-bridge/internal/server"
)

func TestPBKDF2SHA256Vector(t *testing.T) {
	got := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 32))
	want := "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"
	if got != want {
		t.Fatalf("PBKDF2 mismatch: got %s want %s", got, want)
	}
}

func TestLoadAuthAndLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.json")
	auth, note, err := LoadAuth(path, "correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if note != "" {
		t.Fatalf("unexpected initial password note: %s", note)
	}
	if _, _, err := auth.Login("admin", "wrong-password", "127.0.0.1"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, sess, err := auth.Login("admin", "correct-horse-battery", "127.0.0.1"); err != nil {
		t.Fatal(err)
	} else if sess.CSRF == "" {
		t.Fatal("empty csrf token")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("web config missing: %v", err)
	}
}

func TestValidHostname(t *testing.T) {
	valid := []string{"ARCH", "arch-pi5", "icom-7300"}
	for _, s := range valid {
		if !validHostname(s) {
			t.Errorf("valid hostname rejected: %q", s)
		}
	}
	invalid := []string{"", "-arch", "arch-", "arch pi", "a/b"}
	for _, s := range invalid {
		if validHostname(s) {
			t.Errorf("invalid hostname accepted: %q", s)
		}
	}
}

func TestFirstRunSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.json")
	auth, note, err := LoadAuth(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if note != "" || !auth.NeedsSetup() {
		t.Fatal("expected first-run setup mode")
	}
	if _, sess, err := auth.Setup("admin", "setup-password", "127.0.0.1"); err != nil {
		t.Fatal(err)
	} else if sess.CSRF == "" {
		t.Fatal("empty setup session csrf")
	}
	if auth.NeedsSetup() {
		t.Fatal("setup mode did not finish")
	}
	if _, _, err := auth.Setup("admin", "another-password", "127.0.0.1"); err == nil {
		t.Fatal("second setup unexpectedly accepted")
	}
	if _, _, err := auth.Login("admin", "setup-password", "127.0.0.1"); err != nil {
		t.Fatalf("login after setup failed: %v", err)
	}
}

func TestPasswordChangeInvalidatesOldSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.json")
	auth, _, err := LoadAuth(path, "current-password")
	if err != nil {
		t.Fatal(err)
	}
	oldToken, _, err := auth.Login("admin", "current-password", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	newToken, _, err := auth.ChangePassword("current-password", "new-password-123")
	if err != nil {
		t.Fatal(err)
	}
	oldReq := httptest.NewRequest(http.MethodGet, "/", nil)
	oldReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: oldToken})
	if _, _, ok := auth.Lookup(oldReq); ok {
		t.Fatal("old session remained valid after password change")
	}
	newReq := httptest.NewRequest(http.MethodGet, "/", nil)
	newReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: newToken})
	if _, _, ok := auth.Lookup(newReq); !ok {
		t.Fatal("replacement session is not valid")
	}
}

func TestSessionCookieSecureBehindHTTPSProxy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.json")
	auth, _, err := LoadAuth(path, "current-password")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rr := httptest.NewRecorder()
	auth.SetCookie(rr, req, "token")
	if len(rr.Result().Cookies()) == 0 || !rr.Result().Cookies()[0].Secure {
		t.Fatal("HTTPS proxy cookie is not Secure")
	}
}
func TestFirstSetupSyncsGatewayPassword(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	webPath := filepath.Join(dir, "web.json")
	cfg := config.DefaultConfig()
	cfg.Auth.Username = "admin"
	cfg.Auth.Password = "initial-pass"
	cfg.Serial.Driver = "mock"
	cfg.Audio.Driver = "mock"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	auth, _, err := LoadAuth(webPath, "")
	if err != nil {
		t.Fatal(err)
	}
	bridge := server.NewBridge(cfg, slog.Default(), hal.NewMockIC7300(cfg.RealCIVByte()), hal.NewMockAudioEngine())
	s := &Server{cfg: cfg, bridge: bridge, auth: auth, bridgeConfigPath: cfgPath, logger: slog.Default()}

	req := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"username":"operator","password":"setup-password"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	cookieRR := httptest.NewRecorder()
	s.ensureSetupCookie(cookieRR, req)
	cookies := cookieRR.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("missing setup cookie")
	}
	req.AddCookie(cookies[0])
	rr := httptest.NewRecorder()
	s.handleSetup(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("setup status=%d body=%s", rr.Code, rr.Body.String())
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Auth.Username != "operator" || loaded.Auth.Password != "setup-password" {
		t.Fatalf("gateway credentials not synced: %+v", loaded.Auth)
	}
}

package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "arch_gateway_session"
	setupCookie   = "arch_gateway_setup"
	pbkdf2Rounds  = 210000
	pbkdf2KeyLen  = 32
)

type WebConfig struct {
	Username      string `json:"username"`
	PasswordHash  string `json:"password_hash"`
	PasswordSalt  string `json:"password_salt"`
	SessionSecret string `json:"session_secret"`
	SessionHours  int    `json:"session_hours"`
}

type session struct {
	Username  string
	CSRF      string
	ExpiresAt time.Time
}

type Auth struct {
	mu        sync.Mutex
	cfg       WebConfig
	path      string
	setupMode bool
	sessions  map[string]session
	attempts  map[string]*loginAttempt
}

type loginAttempt struct {
	Count int
	Until time.Time
}

func LoadAuth(path, initialPassword string) (*Auth, string, error) {
	a := &Auth{path: path, sessions: map[string]session{}, attempts: map[string]*loginAttempt{}}
	cfg := WebConfig{}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, "", fmt.Errorf("parse web config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("read web config: %w", err)
	} else {
		password := strings.TrimSpace(initialPassword)
		if password != "" {
			if err := validateAdminCredentials("admin", password); err != nil {
				return nil, "", err
			}
			cfg = makeWebConfig("admin", password)
			if err := writeJSONAtomic(path, cfg, 0600); err != nil {
				return nil, "", fmt.Errorf("create web config: %w", err)
			}
		} else {
			a.setupMode = true
			a.cfg = WebConfig{Username: "admin", SessionHours: 12}
			return a, "", nil
		}
	}
	if cfg.Username == "" {
		cfg.Username = "admin"
	}
	if cfg.SessionHours <= 0 || cfg.SessionHours > 720 {
		cfg.SessionHours = 12
	}
	if cfg.SessionSecret == "" || cfg.PasswordHash == "" || cfg.PasswordSalt == "" {
		return nil, "", errors.New("web config is incomplete; remove it to regenerate credentials")
	}
	a.cfg = cfg
	return a, "", nil
}

func makeWebConfig(username, password string) WebConfig {
	salt := randomBytes(18)
	return WebConfig{
		Username:      username,
		PasswordSalt:  base64.RawStdEncoding.EncodeToString(salt),
		PasswordHash:  base64.RawStdEncoding.EncodeToString(hashPassword(password, salt)),
		SessionSecret: base64.RawStdEncoding.EncodeToString(randomBytes(32)),
		SessionHours:  12,
	}
}

func validateAdminCredentials(username, password string) error {
	username = strings.TrimSpace(username)
	if len(username) < 1 || len(username) > 64 {
		return errors.New("登录用户名长度必须为 1～64 个字符")
	}
	if len(password) < 8 || len(password) > 128 {
		return errors.New("登录密码长度必须为 8～128 个字符")
	}
	return nil
}

func (a *Auth) NeedsSetup() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.setupMode
}

func (a *Auth) Setup(username, password, ip string) (string, session, error) {
	username = strings.TrimSpace(username)
	if err := validateAdminCredentials(username, password); err != nil {
		return "", session{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.setupMode {
		return "", session{}, errors.New("系统已经完成初始化")
	}
	cfg := makeWebConfig(username, password)
	if err := writeJSONAtomic(a.path, cfg, 0600); err != nil {
		return "", session{}, err
	}
	a.cfg = cfg
	a.setupMode = false
	delete(a.attempts, ip)
	return a.newSessionLocked()
}

func (a *Auth) newSessionLocked() (string, session, error) {
	nonce := base64.RawURLEncoding.EncodeToString(randomBytes(32))
	token := a.signSessionNonce(nonce)
	csrf := base64.RawURLEncoding.EncodeToString(randomBytes(24))
	sess := session{Username: a.cfg.Username, CSRF: csrf, ExpiresAt: time.Now().Add(time.Duration(a.cfg.SessionHours) * time.Hour)}
	a.sessions[token] = sess
	return token, sess, nil
}

func (a *Auth) signSessionNonce(nonce string) string {
	secret, _ := base64.RawStdEncoding.DecodeString(a.cfg.SessionSecret)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(nonce))
	return nonce + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *Auth) validSessionToken(token string) bool {
	nonce, sigText, ok := strings.Cut(token, ".")
	if !ok || nonce == "" || sigText == "" {
		return false
	}
	secret, err := base64.RawStdEncoding.DecodeString(a.cfg.SessionSecret)
	if err != nil {
		return false
	}
	wantMAC := hmac.New(sha256.New, secret)
	_, _ = wantMAC.Write([]byte(nonce))
	sig, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		return false
	}
	return hmac.Equal(sig, wantMAC.Sum(nil))
}

func (a *Auth) Username() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.Username
}

func (a *Auth) Login(username, password, ip string) (token string, sess session, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setupMode {
		return "", session{}, errors.New("请先完成首次管理密码设置")
	}
	now := time.Now()
	if p := a.attempts[ip]; p != nil && now.Before(p.Until) {
		return "", session{}, fmt.Errorf("尝试次数过多，请稍后再试")
	}
	salt, err := base64.RawStdEncoding.DecodeString(a.cfg.PasswordSalt)
	if err != nil {
		return "", session{}, errors.New("invalid password salt")
	}
	expected, err := base64.RawStdEncoding.DecodeString(a.cfg.PasswordHash)
	if err != nil {
		return "", session{}, errors.New("invalid password hash")
	}
	got := hashPassword(password, salt)
	ok := subtle.ConstantTimeCompare(got, expected) == 1 && strings.EqualFold(strings.TrimSpace(username), a.cfg.Username)
	if !ok {
		p := a.attempts[ip]
		if p == nil || now.After(p.Until) {
			p = &loginAttempt{}
			a.attempts[ip] = p
		}
		p.Count++
		if p.Count >= 5 {
			p.Until = now.Add(5 * time.Minute)
			p.Count = 0
		}
		return "", session{}, fmt.Errorf("用户名或密码错误")
	}
	delete(a.attempts, ip)
	return a.newSessionLocked()
}

func (a *Auth) Lookup(r *http.Request) (string, session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return "", session{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.validSessionToken(c.Value) {
		return "", session{}, false
	}
	s, ok := a.sessions[c.Value]
	if !ok {
		return "", session{}, false
	}
	if time.Now().After(s.ExpiresAt) {
		delete(a.sessions, c.Value)
		return "", session{}, false
	}
	return c.Value, s, true
}

func (a *Auth) Logout(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, token)
}

func (a *Auth) ChangePassword(currentPassword, newPassword string) (string, session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := validateAdminCredentials(a.cfg.Username, newPassword); err != nil {
		return "", session{}, err
	}
	salt, err := base64.RawStdEncoding.DecodeString(a.cfg.PasswordSalt)
	if err != nil {
		return "", session{}, errors.New("invalid password salt")
	}
	expected, err := base64.RawStdEncoding.DecodeString(a.cfg.PasswordHash)
	if err != nil {
		return "", session{}, errors.New("invalid password hash")
	}
	if subtle.ConstantTimeCompare(hashPassword(currentPassword, salt), expected) != 1 {
		return "", session{}, errors.New("当前登录密码不正确")
	}
	cfg := makeWebConfig(a.cfg.Username, newPassword)
	if err := writeJSONAtomic(a.path, cfg, 0600); err != nil {
		return "", session{}, err
	}
	a.cfg = cfg
	a.sessions = map[string]session{}
	a.attempts = map[string]*loginAttempt{}
	return a.newSessionLocked()
}

func (a *Auth) ChangeCredentials(username, password string) (string, session, error) {
	username = strings.TrimSpace(username)
	if len(username) < 1 || len(username) > 64 {
		return "", session{}, errors.New("登录用户名长度必须为 1～64 个字符")
	}
	if len(password) < 8 || len(password) > 128 {
		return "", session{}, errors.New("登录密码长度必须为 8～128 个字符")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := makeWebConfig(username, password)
	if err := writeJSONAtomic(a.path, cfg, 0600); err != nil {
		return "", session{}, err
	}
	a.cfg = cfg
	a.sessions = map[string]session{}
	a.attempts = map[string]*loginAttempt{}
	return a.newSessionLocked()
}

func (a *Auth) SetCookie(w http.ResponseWriter, r *http.Request, token string) {
	a.mu.Lock()
	maxAge := a.cfg.SessionHours * 3600
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

func (a *Auth) ClearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

func requestIsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return b
}

func hashPassword(password string, salt []byte) []byte {
	return pbkdf2SHA256([]byte(password), salt, pbkdf2Rounds, pbkdf2KeyLen)
}

func pbkdf2SHA256(password, salt []byte, iterations, keyLen int) []byte {
	hLen := sha256.Size
	blocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(sha256.New, password)
		_, _ = mac.Write(salt)
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], uint32(block))
		_, _ = mac.Write(idx[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			mac = hmac.New(sha256.New, password)
			_, _ = mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func writeJSONAtomic(path string, value any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".arch-gateway-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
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
	return os.Rename(tmpName, path)
}

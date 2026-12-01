package admin

import "testing"

func TestReleaseURLValidation(t *testing.T) {
	valid := []string{
		"https://hljrsa.cn:50113/releases/apps/arch-icom-gateway/1.0.6/download.tar.gz",
		"https://hljrsa.cn/releases/latest/arch-icom-gateway/download.tar.gz",
	}
	for _, raw := range valid {
		if err := validateReleaseURL(raw); err != nil {
			t.Errorf("valid URL rejected: %s: %v", raw, err)
		}
	}
	invalid := []string{
		"http://hljrsa.cn/releases/latest/x",
		"https://evil.example/releases/latest/x",
		"https://hljrsa.cn/not-releases/x",
	}
	for _, raw := range invalid {
		if err := validateReleaseURL(raw); err == nil {
			t.Errorf("invalid URL accepted: %s", raw)
		}
	}
}

func TestSHA256Validation(t *testing.T) {
	if !validSHA256("6982139ec96e1ddd03f20f1b69967997312089ad3eaa634f909b67a4fa172fd0") {
		t.Fatal("valid SHA256 rejected")
	}
	if validSHA256("xyz") || validSHA256("") {
		t.Fatal("invalid SHA256 accepted")
	}
}

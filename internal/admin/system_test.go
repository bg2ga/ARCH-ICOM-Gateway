package admin

import (
	"testing"

	"ic7300-lan-bridge/internal/hal"
)

func TestNormalizeRadioModel(t *testing.T) {
	cases := map[string]string{
		"Silicon_Labs_CP2102_USB_to_UART_Bridge_Controller_IC-7300_02033032": "IC-7300",
		"IC 9700":         "IC-9700",
		"IC-7300MK2":      "IC-7300MK2",
		"ic_7100":         "IC-7100",
		"USB Audio CODEC": "",
	}
	for input, want := range cases {
		if got := normalizeRadioModel(input); got != want {
			t.Errorf("normalizeRadioModel(%q)=%q want %q", input, got, want)
		}
	}
}

func TestNormalizeClientName(t *testing.T) {
	cases := map[string]string{
		"ARCH ICOM高级�": "ARCH ICOM高级版",
		"ARCH ICOM高级版": "ARCH ICOM高级版",
		"ARCH基础版":      "ARCH-ICOM基础版",
		"ARCH-ICOM海能达": "ARCH-ICOM海能达",
		"RS-BA1 2.8":   "RS-BA1",
	}
	for input, want := range cases {
		if got := normalizeClientName(input); got != want {
			t.Errorf("normalizeClientName(%q)=%q want %q", input, got, want)
		}
	}
}
func TestRecommendedAudioUIDPrefersUSBRadioAudio(t *testing.T) {
	devices := []hal.AudioDeviceOption{
		{Name: "Built-in Audio", UID: "builtin"},
		{Name: "USB Audio CODEC", UID: "usb-codec"},
	}
	if got := recommendedAudioUID(devices); got != "usb-codec" {
		t.Fatalf("recommendedAudioUID=%q", got)
	}
	if got := recommendedAudioUID(nil); got != "" {
		t.Fatalf("empty recommendation=%q", got)
	}
}

package admin

import "testing"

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

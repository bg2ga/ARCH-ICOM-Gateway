package hal

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const AutoDevice = "auto"

// IsAutoDevice treats empty and legacy automatic values as automatic discovery.
func IsAutoDevice(value string) bool {
	v := strings.TrimSpace(value)
	return v == "" || strings.EqualFold(v, AutoDevice)
}

// DiscoverSerialDevices returns USB serial candidates in stable order.
func DiscoverSerialDevices() []string {
	seen := map[string]bool{}
	var out []string
	for _, pattern := range []string{"/dev/ttyUSB*", "/dev/ttyACM*"} {
		paths, _ := filepath.Glob(pattern)
		for _, p := range paths {
			if seen[p] {
				continue
			}
			if info, err := os.Stat(p); err == nil && info.Mode()&os.ModeDevice != 0 {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

func resolveSerialDevice(configured string) string {
	configured = strings.TrimSpace(configured)
	if !IsAutoDevice(configured) {
		if _, err := os.Stat(configured); err == nil {
			return configured
		}
		// A re-plugged USB adapter often changes ttyUSB0 to ttyUSB1. Recover
		// automatically instead of leaving an old saved path unusable.
	}
	devices := DiscoverSerialDevices()
	if len(devices) == 0 {
		return configured
	}
	return devices[0]
}

// IsLikelyUSBAudio identifies the USB audio endpoints exposed by ICOM radios.
func IsLikelyUSBAudio(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return false
	}
	return strings.Contains(upper, "USB AUDIO") ||
		strings.Contains(upper, "USB-AUDIO") ||
		strings.Contains(upper, "ICOM") ||
		strings.Contains(upper, "IC-705") ||
		strings.Contains(upper, "IC-7100") ||
		strings.Contains(upper, "IC-7300") ||
		strings.Contains(upper, "IC-9700")
}

package config

import "testing"

func TestValidateRejectsUnsafeOrInvalidProfiles(t *testing.T) {
	base := func() *Config {
		cfg := DefaultConfig()
		cfg.Auth.Username = "user"
		cfg.Auth.Password = "pass1234"
		return cfg
	}
	cases := []struct {
		name string
		edit func(*Config)
	}{
		{"bad bind", func(c *Config) { c.BindAddr = "not-an-ip" }},
		{"bad serial driver", func(c *Config) { c.Serial.Driver = "wat" }},
		{"bad audio driver", func(c *Config) { c.Audio.Driver = "wat" }},
		{"mismatched civ", func(c *Config) { c.Radio.EmulatedCIVAddr = "0xA4" }},
		{"bad shim pair", func(c *Config) { c.Radio.EnableMK2Shim = true }},
		{"bad baud", func(c *Config) { c.Serial.BaudRate = 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.edit(cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestValidateMK2Profile(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Auth.Username = "user"
	cfg.Auth.Password = "pass1234"
	cfg.Radio.EmulatedModel = "IC-7300MK2"
	cfg.Radio.EmulatedCIVAddr = "0xB6"
	cfg.Radio.RealCIVAddr = "0x94"
	cfg.Radio.EnableMK2Shim = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid MK2 profile rejected: %v", err)
	}
}

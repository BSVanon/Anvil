package config

import "testing"

// overlay.uhrp_legacy_admit is on unless set off (v3.10.1 behaviour), and a
// TOML written before the key existed still loads with it on.
func TestUHRPLegacyAdmitKey(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Overlay.UHRPLegacyAdmit {
		t.Fatal("overlay.uhrp_legacy_admit must default to true")
	}
	cfg, err = Parse([]byte("[overlay]\nenabled = true\n"))
	if err != nil || !cfg.Overlay.UHRPLegacyAdmit {
		t.Fatalf("a TOML without the key: err=%v admit=%v", err, cfg.Overlay.UHRPLegacyAdmit)
	}
	cfg, err = Parse([]byte("[overlay]\nuhrp_legacy_admit = false\n"))
	if err != nil || cfg.Overlay.UHRPLegacyAdmit {
		t.Fatalf("uhrp_legacy_admit = false: err=%v admit=%v", err, cfg.Overlay.UHRPLegacyAdmit)
	}
	cfg, err = Parse([]byte("[overlay]\nuhrp_legacy_admit = true\n"))
	if err != nil || !cfg.Overlay.UHRPLegacyAdmit {
		t.Fatalf("uhrp_legacy_admit = true: err=%v admit=%v", err, cfg.Overlay.UHRPLegacyAdmit)
	}
}

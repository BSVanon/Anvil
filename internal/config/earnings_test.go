package config

import (
	"strings"
	"testing"
)

func TestEarningsPrivacySettingsDefaultsOverridesAndValidation(t *testing.T) {
	cfg, err := Load(writeTestConfig(t, t.TempDir(), "[node]\nname = \"test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Payment.LegacyFixedPayee || cfg.Wallet.BondSats != 0 || cfg.Bond.MinSats != 0 {
		t.Fatalf("defaults: payment=%+v wallet=%+v bond=%+v", cfg.Payment, cfg.Wallet, cfg.Bond)
	}

	cfg, err = Load(writeTestConfig(t, t.TempDir(), "[payment]\nlegacy_fixed_payee = false\n[wallet]\nbond_sats = 900\n[bond]\nmin_sats = 700\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Payment.LegacyFixedPayee || cfg.Wallet.BondSats != 900 || cfg.Bond.MinSats != 700 {
		t.Fatalf("overrides: payment=%+v wallet=%+v bond=%+v", cfg.Payment, cfg.Wallet, cfg.Bond)
	}

	for _, body := range []string{"[wallet]\nbond_sats = -1\n", "[bond]\nmin_sats = -1\n"} {
		if _, err := Load(writeTestConfig(t, t.TempDir(), body)); err == nil || !strings.Contains(err.Error(), "must not be negative") {
			t.Fatalf("negative setting error = %v", err)
		}
	}
}

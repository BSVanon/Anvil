package config

import (
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestChannelSettingsDefaultsAndKnownKeys(t *testing.T) {
	cfg, err := Parse([]byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Channels.Enabled || cfg.Channels.CloseMarginBlocks != 144 || cfg.Channels.DefaultLockBlocks != 1008 || cfg.Channels.MaxLockBlocks != 8640 || cfg.Channels.MinFeeSatoshis != 100 || cfg.Channels.MinOutputSatoshis != 1 ||
		cfg.Channels.MaxPendingPerPayer != 4 || cfg.Channels.MaxPending != 1000 || cfg.Channels.MaxChannels != 10000 || cfg.Channels.OpenExpirySeconds != 3600 || cfg.Channels.MaxBEEFBytes != 1<<20 || cfg.Channels.StaleTipMinutes != 90 || cfg.Channels.TerminalKeepBlocks != 144 {
		t.Fatalf("channel defaults = %+v", cfg.Channels)
	}
	found := map[string]bool{}
	for _, key := range settings.KnownKeys(Config{}) {
		found[key.Name] = true
	}
	for _, key := range []string{
		"channels.enabled", "channels.close_margin_blocks", "channels.default_lock_blocks", "channels.max_lock_blocks", "channels.min_fee_sats", "channels.min_output_sats",
		"channels.max_pending_per_payer", "channels.max_pending", "channels.max_channels", "channels.open_expiry_seconds", "channels.max_beef_bytes", "channels.stale_tip_minutes", "channels.terminal_keep_blocks",
	} {
		if !found[key] {
			t.Errorf("settings API and --set do not know %s", key)
		}
	}
	for _, assignment := range []string{
		"channels.enabled=true", "channels.close_margin_blocks=10", "channels.default_lock_blocks=26",
		"channels.max_lock_blocks=100", "channels.min_fee_sats=1", "channels.min_output_sats=2", "channels.max_pending_per_payer=2",
		"channels.max_pending=20", "channels.max_channels=200", "channels.open_expiry_seconds=60", "channels.max_beef_bytes=2048", "channels.stale_tip_minutes=30", "channels.terminal_keep_blocks=10",
	} {
		if _, err := settings.ParseAssignment(Config{}, assignment); err != nil {
			t.Errorf("--set/settings assignment %q: %v", assignment, err)
		}
	}
}

func TestChannelSettingsValidateMinimumLockInvariant(t *testing.T) {
	for name, input := range map[string]string{
		"zero margin":        "close_margin_blocks = 0\n",
		"short default lock": "close_margin_blocks = 100\ndefault_lock_blocks = 205\n",
		"max below default":  "default_lock_blocks = 1000\nmax_lock_blocks = 999\n",
		"zero fee":           "min_fee_sats = 0\n",
		"zero output":        "min_output_sats = 0\n",
		"unusable deposit":   "min_fee_sats = 2099999999999999\nmin_output_sats = 2\n",
		"zero pending":       "max_pending = 0\n",
		"payer above global": "max_pending_per_payer = 1001\n",
		"global above total": "max_pending = 10001\n",
		"zero expiry":        "open_expiry_seconds = 0\n",
		"oversize beef":      "max_beef_bytes = 16777217\n",
		"zero stale tip":     "stale_tip_minutes = 0\n",
		"zero terminal keep": "terminal_keep_blocks = 0\n",
		"huge terminal keep": "terminal_keep_blocks = 10000001\n",
		"huge stale tip":     "stale_tip_minutes = 10081\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte("[channels]\n" + input))
			if err == nil || !strings.Contains(err.Error(), "channels.") {
				t.Fatalf("got %v", err)
			}
		})
	}
	cfg, err := Parse([]byte("[channels]\nenabled = true\nclose_margin_blocks = 10\ndefault_lock_blocks = 26\nmax_lock_blocks = 100\nmin_fee_sats = 1\n"))
	if err != nil || !cfg.Channels.Enabled {
		t.Fatalf("boundary settings: %+v, %v", cfg, err)
	}
}

func TestUnknownChannelSettingIsRefused(t *testing.T) {
	if _, err := Parse([]byte("[channels]\nmax_pendng = 4\n")); err == nil || !strings.Contains(err.Error(), "channels.max_pendng") {
		t.Fatalf("unknown channel setting = %v", err)
	}
}

func TestChannelAdmissionContractIsDocumented(t *testing.T) {
	settingsDoc, err := os.ReadFile("../../docs/operator/settings.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"channels.min_output_sats", "channels.max_pending_per_payer", "channels.max_pending",
		"channels.max_channels", "channels.open_expiry_seconds", "channels.max_beef_bytes", "channels.stale_tip_minutes", "channels.terminal_keep_blocks",
	} {
		if !strings.Contains(string(settingsDoc), "`"+key+"`") {
			t.Errorf("settings reference omits %s", key)
		}
	}
	apiDoc, err := os.ReadFile("../../docs/API_REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, contract := range []string{
		"authentication is mandatory", "too-many-channels", "beef-too-large",
		"min_fee_sats + min_output_sats", "open_expiry_seconds", "byte-identical `402",
	} {
		if !strings.Contains(string(apiDoc), contract) {
			t.Errorf("API reference omits %q", contract)
		}
	}
}

package config

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestUpgradeDiscoveryDefaultsAndValidation(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upgrade.Discovery != UpgradeDiscoveryHostedThenChain || cfg.Upgrade.DiscoveryAddress != DefaultReleaseDiscoveryAddress {
		t.Fatalf("upgrade defaults = %+v", cfg.Upgrade)
	}
	for _, raw := range []string{
		"[upgrade]\ndiscovery='elsewhere'\n",
		"[upgrade]\ndiscovery_address='not-an-address'\n",
		"[upgrade]\ndiscovery_address='mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn'\n",
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid upgrade settings: %s", raw)
		}
	}
	for _, mode := range []string{UpgradeDiscoveryHostedThenChain, UpgradeDiscoveryHosted, UpgradeDiscoveryChain} {
		if _, err := Parse([]byte("[upgrade]\ndiscovery='" + mode + "'\n")); err != nil {
			t.Fatalf("mode %s: %v", mode, err)
		}
	}
}

func TestUpgradeDiscoveryRejectsChecksumInvalidAddress(t *testing.T) {
	_, err := Parse([]byte("[upgrade]\ndiscovery_address='1B1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa'\n"))
	if err == nil {
		t.Fatal("accepted checksum-invalid discovery address")
	}
	if got, want := err.Error(), "upgrade.discovery_address must be a mainnet P2PKH address"; got != want {
		t.Fatalf("error=%q, want %q", got, want)
	}
}

func TestUpgradeKeysUseEverySettingsSurface(t *testing.T) {
	want := map[string]bool{"upgrade.discovery": false, "upgrade.discovery_address": false}
	for _, key := range settings.KnownKeys(Config{}) {
		if _, ok := want[key.Name]; ok {
			want[key.Name] = true
			if key.RootOnly || key.Secret {
				t.Fatalf("upgrade setting metadata for %s = %+v", key.Name, key)
			}
			if settings.Applies(key.Name) != settings.AppliesNow {
				t.Fatalf("%s does not apply to the next discovery run", key.Name)
			}
		}
	}
	for key, found := range want {
		if !found {
			t.Fatalf("settings surface omitted %s", key)
		}
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadWithOverlay loads a base config file holding base, with overlay served
// as the settings overlay.
func loadWithOverlay(t *testing.T, base, overlay string) (*Config, bool, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "anvil.toml")
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadWithOverlayReader(path, func(string) ([]byte, error) { return []byte(overlay), nil })
}

const proxyOverlayNet = "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'all'\n"

// An overlay that is invalid for an unrelated key is dropped, but its [net]
// proxy settings must still apply: dropping them would send direct the traffic
// the operator routed through the proxy.
func TestInvalidOverlayKeepsItsProxySettings(t *testing.T) {
	cfg, valid, err := loadWithOverlay(t, "", proxyOverlayNet+"[overlay]\nno_such_key = 1\n")
	if err != nil {
		t.Fatal(err)
	}
	if valid {
		t.Fatal("the overlay is invalid and must be reported as such")
	}
	if cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
		t.Fatalf("[net] = %+v after an invalid overlay; the proxy settings were dropped", cfg.Net)
	}
	if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "unknown config key at TOML entry 5") || strings.Contains(got, "no_such_key") {
		t.Fatalf("warnings %q do not identify the bad entry safely", got)
	}
}

// The overlay's mode composes with the base's proxy, key by key, as a valid
// overlay does.
func TestInvalidOverlayNetKeysLayerOverTheBase(t *testing.T) {
	base := "[net]\nproxy = 'socks5h://127.0.0.1:9050'\n"
	cfg, _, err := loadWithOverlay(t, base, "[net]\nproxy_mode = 'onion'\n[overlay]\nno_such_key = 1\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Net.ProxyMode != "onion" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
		t.Fatalf("[net] = %+v, want the base proxy with the overlay's mode", cfg.Net)
	}
}

// An invalid overlay with no [net] section changes nothing about the network.
func TestInvalidOverlayWithoutNetKeepsTheBaseNet(t *testing.T) {
	base := "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'all'\n"
	cfg, _, err := loadWithOverlay(t, base, "[overlay]\nno_such_key = 1\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
		t.Fatalf("[net] = %+v, want the base's", cfg.Net)
	}
	cfg, _, err = loadWithOverlay(t, "", "[overlay]\nno_such_key = 1\n")
	if err != nil || cfg.Net.ProxyMode != "off" || cfg.Net.Proxy != "" {
		t.Fatalf("no proxy anywhere: [net] = %+v, err %v", cfg.Net, err)
	}
}

// An overlay whose [net] cannot be used, against a base that is already as
// strict, loads on the base's net settings with a warning naming the problem;
// a base proxy is never dropped by it.
func TestOverlayWithUnusableNetKeepsTheBaseNetAndWarns(t *testing.T) {
	base := "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'all'\n"
	for _, net := range []string{
		"[net]\nproxy_mode = 'tor'\n",
		"[net]\nproxy = 'socks5://127.0.0.1:9050'\n",
		"[net]\nproxy_mode = true\n",
	} {
		cfg, valid, err := loadWithOverlay(t, base, net+"[overlay]\nno_such_key = 1\n")
		if err != nil || valid {
			t.Errorf("%q: valid %v, err %v, want a load with the overlay ignored", net, valid, err)
			continue
		}
		if cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
			t.Errorf("%q: [net] = %+v, want the base's", net, cfg.Net)
		}
		if got := strings.Join(cfg.Warnings, "\n"); !strings.Contains(got, "[net] in the ignored settings.toml cannot be used") {
			t.Errorf("%q: warnings %q do not say the overlay's [net] was unusable", net, got)
		}
	}
}

// A valid overlay is unchanged by the fix.
func TestValidOverlayNetStillApplies(t *testing.T) {
	cfg, valid, err := loadWithOverlay(t, "", proxyOverlayNet)
	if err != nil || !valid {
		t.Fatalf("valid overlay: valid %v, err %v", valid, err)
	}
	if cfg.Net.ProxyMode != "all" {
		t.Fatalf("[net] = %+v", cfg.Net)
	}
}

// An overlay that is not TOML at all has no readable [net]; the base is used
// with the usual warning and the load does not fail.
func TestUnparsableOverlayStillLoadsTheBase(t *testing.T) {
	cfg, valid, err := loadWithOverlay(t, "", "this is = = not toml [[")
	if err != nil || valid || cfg == nil {
		t.Fatalf("unparsable overlay: cfg %v valid %v err %v", cfg != nil, valid, err)
	}
}

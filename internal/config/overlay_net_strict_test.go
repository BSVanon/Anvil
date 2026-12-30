package config

import (
	"strings"
	"testing"
)

const (
	baseAllProxy   = "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'all'\n"
	baseOnionProxy = "[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'onion'\n"
	badOverlayKey  = "[overlay]\nno_such_key = 1\n"
)

func warnings(cfg *Config) string { return strings.Join(cfg.Warnings, "\n") }

// An invalid overlay never weakens the base's [net]: a weaker mode in it is not
// applied, and the warning does not claim traffic stays proxied when it says
// otherwise.
func TestInvalidOverlayNeverWeakensTheBaseNet(t *testing.T) {
	for _, tc := range []struct{ name, base, overlay, mode string }{
		{"all to off", baseAllProxy, "[net]\nproxy_mode = 'off'\n", "all"},
		{"all to onion", baseAllProxy, "[net]\nproxy_mode = 'onion'\n", "all"},
		{"onion to off", baseOnionProxy, "[net]\nproxy_mode = 'off'\n", "onion"},
		{"all, proxy cleared", baseAllProxy, "[net]\nproxy = ''\nproxy_mode = 'off'\n", "all"},
	} {
		cfg, valid, err := loadWithOverlay(t, tc.base, tc.overlay+badOverlayKey)
		if err != nil || valid {
			t.Fatalf("%s: valid %v, err %v", tc.name, valid, err)
		}
		if cfg.Net.ProxyMode != tc.mode || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" || cfg.Net.ProxyUnusable {
			t.Errorf("%s: [net] = %+v, want the base's, whole", tc.name, cfg.Net)
		}
		if got := warnings(cfg); !strings.Contains(got, "weaker than the base") || strings.Contains(got, "does not go direct") {
			t.Errorf("%s: warnings %q do not say the base was kept", tc.name, got)
		}
	}
}

// At the same strictness the overlay's values win; a stricter overlay applies.
func TestInvalidOverlayNetAtLeastAsStrictApplies(t *testing.T) {
	cfg, _, err := loadWithOverlay(t, baseAllProxy, "[net]\nproxy = 'socks5h://127.0.0.1:9150'\n"+badOverlayKey)
	if err != nil || cfg.Net.Proxy != "socks5h://127.0.0.1:9150" || cfg.Net.ProxyMode != "all" {
		t.Fatalf("equal strictness: [net] = %+v, err %v, want the overlay's proxy", cfg.Net, err)
	}
	cfg, _, err = loadWithOverlay(t, baseOnionProxy, "[net]\nproxy_mode = 'all'\n"+badOverlayKey)
	if err != nil || cfg.Net.ProxyMode != "all" || cfg.Net.ProxyUnusable {
		t.Fatalf("stricter overlay: [net] = %+v, err %v", cfg.Net, err)
	}
}

// An unusable proxy request that the base does not already cover fails closed:
// the strictness asked for stays, with no usable proxy, and nothing goes direct.
func TestInvalidOverlayUnusableProxyFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, base, overlay, mode string }{
		{"socks5 scheme", "", "[net]\nproxy = 'socks5://127.0.0.1:9050'\nproxy_mode = 'all'\n", "all"},
		{"socks5 scheme, onion", "", "[net]\nproxy = 'socks5://127.0.0.1:9050'\nproxy_mode = 'onion'\n", "onion"},
		{"unknown mode", "", "[net]\nproxy_mode = 'tor'\n", "all"},
		{"mode all without a proxy", "", "[net]\nproxy_mode = 'all'\n", "all"},
		{"onion base, bad all", baseOnionProxy, "[net]\nproxy = 'socks5://127.0.0.1:9050'\nproxy_mode = 'all'\n", "all"},
	} {
		cfg, valid, err := loadWithOverlay(t, tc.base, tc.overlay+badOverlayKey)
		if err != nil || valid {
			t.Fatalf("%s: valid %v, err %v, want a load with the overlay ignored", tc.name, valid, err)
		}
		if cfg.Net.ProxyMode != tc.mode || cfg.Net.Proxy != "" || !cfg.Net.ProxyUnusable {
			t.Errorf("%s: [net] = %+v, want mode %s with no usable proxy", tc.name, cfg.Net, tc.mode)
		}
		got := warnings(cfg)
		if !strings.Contains(got, "no usable proxy") || !strings.Contains(got, "none goes direct") || strings.Contains(got, "127.0.0.1") {
			t.Errorf("%s: warnings %q", tc.name, got)
		}
	}
}

// A bad proxy with mode off asks for nothing the node would leak: the base's
// net settings stay.
func TestInvalidOverlayBadProxyUnderOffKeepsTheBase(t *testing.T) {
	cfg, _, err := loadWithOverlay(t, "", "[net]\nproxy = 'socks5://127.0.0.1:9050'\n"+badOverlayKey)
	if err != nil || cfg.Net.ProxyMode != "off" || cfg.Net.Proxy != "" || cfg.Net.ProxyUnusable {
		t.Fatalf("[net] = %+v, err %v", cfg.Net, err)
	}
}

// An unknown key inside the overlay's [net] is skipped by itself: the valid
// keys stay, including when a proxy and mode arrive with a key from a newer
// version.
func TestInvalidOverlayNetUnknownKeyIsSkippedAlone(t *testing.T) {
	cfg, valid, err := loadWithOverlay(t, "", proxyOverlayNet+"future_key = 'x'\n"+badOverlayKey)
	if err != nil || valid {
		t.Fatalf("valid %v, err %v", valid, err)
	}
	if cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" || cfg.Net.ProxyUnusable {
		t.Fatalf("[net] = %+v, want the overlay's valid proxy kept", cfg.Net)
	}
	if got := warnings(cfg); !strings.Contains(got, "unknown key(s) at sorted [net] entries [1]") || strings.Contains(got, "future_key") {
		t.Fatalf("warnings %q do not safely locate the skipped key", got)
	}
	// An unknown key alone asks for nothing: the base stays.
	cfg, _, err = loadWithOverlay(t, baseAllProxy, "[net]\nproxy_mod = 'off'\n"+badOverlayKey)
	if err != nil || cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
		t.Fatalf("[net] = %+v, err %v", cfg.Net, err)
	}
}

// At equal strictness an ignored overlay can switch the proxy: it applies, and
// the warning says the proxy changed without echoing either URL.
func TestInvalidOverlayNetSaysWhenTheProxyChanged(t *testing.T) {
	cfg, _, err := loadWithOverlay(t, baseAllProxy, "[net]\nproxy = 'socks5h://127.0.0.1:9150'\n"+badOverlayKey)
	if err != nil || cfg.Net.Proxy != "socks5h://127.0.0.1:9150" {
		t.Fatalf("[net] = %+v, err %v", cfg.Net, err)
	}
	got := warnings(cfg)
	if !strings.Contains(got, "replaces the base's proxy") || strings.Contains(got, "9050") || strings.Contains(got, "9150") {
		t.Errorf("warnings %q do not say the proxy changed, or echo a URL", got)
	}
	// The same proxy is no change; a stricter mode is not a switch of proxy.
	cfg, _, err = loadWithOverlay(t, baseAllProxy, "[net]\nproxy = 'socks5h://127.0.0.1:9050'\n"+badOverlayKey)
	if err != nil || strings.Contains(warnings(cfg), "replaces the base's proxy") {
		t.Errorf("same proxy: err %v, warnings %q", err, warnings(cfg))
	}
	cfg, _, err = loadWithOverlay(t, baseOnionProxy, "[net]\nproxy_mode = 'all'\n"+badOverlayKey)
	if err != nil || strings.Contains(warnings(cfg), "replaces the base's proxy") {
		t.Errorf("stricter mode: err %v, warnings %q", err, warnings(cfg))
	}
}

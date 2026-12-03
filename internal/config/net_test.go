package config

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestNetDefaultsToDirect(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Net.Proxy != "" || cfg.Net.ProxyMode != "off" {
		t.Fatalf("default [net] = %+v, want no proxy and mode off", cfg.Net)
	}
}

func TestNetAcceptsEachMode(t *testing.T) {
	for _, doc := range []string{
		"[net]\nproxy_mode = 'off'\n",
		"[net]\nproxy_mode = 'onion'\n", // allowed; doctor warns that .onion hosts are unreachable
		"[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'onion'\n",
		"[net]\nproxy = 'socks5h://127.0.0.1:9050'\nproxy_mode = 'all'\n",
		"[net]\nproxy = 'socks5h://127.0.0.1:9050'\n", // a proxy alone changes nothing
	} {
		cfg, err := Parse([]byte(doc))
		if err != nil {
			t.Fatalf("%q: %v", doc, err)
		}
		if cfg.Net.ProxyMode == "" {
			t.Fatalf("%q: the mode was not normalized", doc)
		}
	}
}

func TestNetRefusesUnsafeSettings(t *testing.T) {
	for _, tc := range []struct{ doc, want string }{
		{"[net]\nproxy_mode = 'all'\n", "needs net.proxy"},
		{"[net]\nproxy = 'socks5://127.0.0.1:9050'\nproxy_mode = 'all'\n", "socks5h"},
		{"[net]\nproxy = 'socks5h://u:p@127.0.0.1:9050'\nproxy_mode = 'all'\n", "net.proxy"},
		{"[net]\nproxy_mode = 'tor'\n", "net.proxy_mode"},
		{"[net]\nproxy_mod = 'all'\n", "unknown [net] key"},
	} {
		_, err := Parse([]byte(tc.doc))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: want an error containing %q, got %v", tc.doc, tc.want, err)
		}
		if err != nil && strings.Contains(err.Error(), "u:p") {
			t.Errorf("%q: the error repeats proxy credentials: %v", tc.doc, err)
		}
	}
}

func TestNetKeysAreOrdinarySettings(t *testing.T) {
	if err := settings.ValidatePolicyCoverage(Config{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"net.proxy": false, "net.proxy_mode": false}
	for _, key := range settings.KnownKeys(Config{}) {
		if _, ok := want[key.Name]; !ok {
			continue
		}
		want[key.Name] = true
		if key.RootOnly || key.Secret {
			t.Fatalf("%s metadata = %+v, want an ordinary setting", key.Name, key)
		}
		if settings.Applies(key.Name) != settings.AppliesRestart {
			t.Fatalf("%s must apply at restart", key.Name)
		}
	}
	for key, found := range want {
		if !found {
			t.Fatalf("the settings registry omits %s", key)
		}
	}
}

// TestNetSettingsStoreRefusesAllWithoutAProxy: `anvil config set` and the
// admin settings route validate the merged config, so mode all cannot be
// set before a proxy is, and the overlay value reaches Load.
func TestNetSettingsStoreRefusesAllWithoutAProxy(t *testing.T) {
	path := writeSettingsFixture(t, "", "")
	store := settings.NewStore(path, Config{}, func(raw []byte) (any, error) { return Parse(raw) })
	if _, err := store.Set("net.proxy_mode", `"all"`, settings.OverlayLayer); err == nil {
		t.Fatal("mode all was set with no proxy")
	}
	if _, err := store.Set("net.proxy", `"socks5h://127.0.0.1:9050"`, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("net.proxy_mode", `"all"`, settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Net.ProxyMode != "all" || cfg.Net.Proxy != "socks5h://127.0.0.1:9050" {
		t.Fatalf("[net] after set = %+v", cfg.Net)
	}
}

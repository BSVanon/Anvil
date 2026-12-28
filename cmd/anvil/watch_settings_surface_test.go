package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config/settings"
)

func TestWatchSettingsUseEverySurfaceAndUnset(t *testing.T) {
	rows := []struct{ key, toml, json, invalid, defaultLiteral string }{
		{"ops.watch_sites",
			`[{"addrs"=["192.0.2.1", "2001:db8::1"], "name"="site.example", "paths"=[]}]`,
			`[{"name":"site.example","addrs":["192.0.2.1","2001:db8::1"],"paths":[]}]`,
			`[{name="private-sentinel",addrs=["192.0.2.1"]}]`, "[]"},
		{"ops.watch_doh", `["https://dns-a.example/dns", "https://dns-b.example/dns"]`, "", `["http://private-sentinel.example"]`, "[]"},
		{"ops.watch_interval", `"5m"`, "", `"private-sentinel"`, `"15m"`},
		{"ops.watch_files_per_pass", "512", "", "513", "32"},
		{"ops.watch_version_hold", `"720h"`, "", `"private-sentinel"`, `"24h"`},
	}
	for _, tc := range rows {
		t.Run(tc.key, func(t *testing.T) {
			if got := settings.Applies(tc.key); got != settings.AppliesRestart {
				t.Fatalf("applies %q, want restart", got)
			}
			for _, set := range []func(*testing.T, string, string) error{setThroughConfigStore, setThroughInstall} {
				if err := set(t, tc.key, tc.toml); err != nil {
					t.Fatal(err)
				}
				checkWatchRefusal(t, tc.key, set(t, tc.key, tc.invalid))
			}
			if tc.json == "" {
				if err := setThroughAdminPatch(t, tc.key, tc.toml); err != nil {
					t.Fatal(err)
				}
				checkWatchRefusal(t, tc.key, setThroughAdminPatch(t, tc.key, tc.invalid))
			} else {
				if err := setThroughAdminPatchJSON(t, tc.key, tc.json, tc.toml); err != nil {
					t.Fatal(err)
				}
				checkWatchRefusal(t, tc.key, setThroughAdminPatchJSON(t, tc.key,
					`[{"name":"private-sentinel","addrs":["192.0.2.1"]}]`, ""))
			}

			store, _ := operationalStore(t)
			if _, err := store.SetAssignment(tc.key+"="+tc.toml, settings.OverlayLayer); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Unset(tc.key, settings.OverlayLayer); err != nil {
				t.Fatal(err)
			}
			entry, err := store.Get(tc.key)
			if err != nil || entry.Source != settings.SourceDefault {
				t.Fatalf("after unset: %+v, %v", entry, err)
			}
			if err := operationalValueMatches(store, tc.key, tc.defaultLiteral); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkWatchRefusal(t *testing.T, key string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private-sentinel") {
		t.Fatalf("expected a fixed refusal naming %s, got %v", key, err)
	}
}

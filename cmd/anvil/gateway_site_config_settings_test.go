package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

const siteConfigKey = "gateway.site_config"
const siteConfigSitesKey = "gateway.site_config_sites"

func TestGatewaySiteConfigSettings(t *testing.T) {
	sites := []string{"site.example", strings.Repeat("a", 64) + "_1"}
	list, err := settings.TOMLLiteral(sites)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ key, value, defaultValue string }{
		{siteConfigKey, `"off"`, `"on"`},
		{siteConfigSitesKey, list, "[]"},
	} {
		t.Run(row.key, func(t *testing.T) {
			if got := settings.Applies(row.key); got != settings.AppliesRestart {
				t.Fatalf("applies %s, want restart", got)
			}
			if err := setThroughAdminPatchJSON(t, row.key, row.value, row.value); err != nil {
				t.Fatal(err)
			}
			store, _ := operationalStore(t)
			if _, err := store.SetAssignment(row.key+"="+row.value, settings.OverlayLayer); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Unset(row.key, settings.OverlayLayer); err != nil {
				t.Fatal(err)
			}
			if err := operationalValueMatches(store, row.key, row.defaultValue); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGatewaySiteConfigSettingsRefusals(t *testing.T) {
	var quotedSites []string
	for i := range 65 {
		quotedSites = append(quotedSites, fmt.Sprintf("%q", fmt.Sprintf("site-%d.example", i)))
	}
	overLimit := "[" + strings.Join(quotedSites, ",") + "]"
	for _, tc := range []struct{ key, value, secret string }{
		{siteConfigKey, `"maybe"`, "maybe"},
		{siteConfigKey, `""`, ""},
		{siteConfigKey, `["private-sentinel"]`, "private-sentinel"},
		{siteConfigSitesKey, overLimit, "site-64.example"},
		{siteConfigSitesKey, `["private-sentinel.example","private-sentinel.example"]`, "private-sentinel"},
		{siteConfigSitesKey, `["Private-Sentinel.example"]`, "Private-Sentinel"},
		{siteConfigSitesKey, `["site.example/private-sentinel"]`, "private-sentinel"},
		{siteConfigSitesKey, `["private-sentinel.example:443"]`, "private-sentinel"},
		{siteConfigSitesKey, `"private-sentinel"`, "private-sentinel"},
	} {
		check := func(err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), tc.key) ||
				tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("expected only a fixed refusal naming %s, got %v", tc.key, err)
			}
		}
		for _, set := range []func(*testing.T, string, string) error{setThroughConfigStore, setThroughInstall, setThroughAdminPatch} {
			check(set(t, tc.key, tc.value))
		}
		path := filepath.Join(t.TempDir(), "anvil.toml")
		if err := os.WriteFile(path, []byte(tc.key+"="+tc.value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(path)
		check(err)
	}
}

func TestGatewaySiteConfigSnapshotUsesSchema(t *testing.T) {
	for _, key := range []string{siteConfigKey, siteConfigSitesKey} {
		if !slices.Contains(currentSettableKeys(), key) {
			t.Errorf("settable schema omits %s", key)
		}
		for release, keys := range settableKeysByRelease() {
			if slices.Contains(keys, key) != versionNewerOrEqual(release, "3.11.0") {
				t.Errorf("unexpected snapshot membership of %s in %s", key, release)
			}
		}
	}
}

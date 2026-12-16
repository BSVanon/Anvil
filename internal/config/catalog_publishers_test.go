package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCatalogPublisherDefaults(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.ExplorerPublisher != DefaultExplorerPublisher || len(cfg.API.AppPublishers) != 0 || cfg.API.ExplorerOrigin != "" {
		t.Fatalf("catalog defaults = %q, %v, %q", cfg.API.ExplorerPublisher, cfg.API.AppPublishers, cfg.API.ExplorerOrigin)
	}
}

func TestExplorerOriginFollowsReleaseInScopedConfig(t *testing.T) {
	t.Run("omitted origin", func(t *testing.T) {
		cfg, err := Load(writeTestConfig(t, t.TempDir(), "[content]\nserve = \"scoped\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.API.ExplorerOrigin != "" || len(cfg.Content.AllowOrigins) != 0 {
			t.Fatalf("effective origin = %q, scope = %v", cfg.API.ExplorerOrigin, cfg.Content.AllowOrigins)
		}
	})

	previous := PreviousExplorerOrigins[0]
	custom := strings.Repeat("AB", 32) + ".2"
	for _, tc := range []struct {
		name, origin, effective, scoped string
	}{
		{"installer default", previous, DefaultExplorerOrigin, DefaultExplorerOrigin},
		{"normalized installer default", strings.Replace(strings.ToUpper(previous), "_", ".", 1), DefaultExplorerOrigin, DefaultExplorerOrigin},
		{"custom origin", custom, custom, strings.ToLower(strings.Replace(custom, ".", "_", 1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("[api]\nexplorer_origin = %q\n[content]\nserve = \"scoped\"\n", tc.origin)
			cfg, err := Load(writeTestConfig(t, t.TempDir(), raw))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.API.ExplorerOrigin != tc.effective || !slices.Equal(cfg.Content.AllowOrigins, []string{tc.scoped}) {
				t.Fatalf("effective origin = %q, scope = %v", cfg.API.ExplorerOrigin, cfg.Content.AllowOrigins)
			}
		})
	}
}

func TestCatalogPublisherKeyValidation(t *testing.T) {
	key := strings.ToUpper(DefaultExplorerPublisher)
	offCurve := "02" + strings.Repeat("ff", 32)
	for _, bad := range []struct{ key, value string }{
		{"explorer_publisher", `"bogus"`},
		{"explorer_publisher", fmt.Sprintf("%q", offCurve)},
		{"app_publishers", `["missing-separator"]`},
		{"app_publishers", `["demo=bogus"]`},
		{"app_publishers", fmt.Sprintf("[%q]", "demo="+offCurve)},
		{"app_publishers", fmt.Sprintf("[%q, %q]", "Demo="+key, "dEMO="+key)},
		{"app_publishers", fmt.Sprintf("[%q]", "="+key)},
	} {
		if _, err := Parse([]byte("[api]\n" + bad.key + "=" + bad.value)); err == nil || !strings.Contains(err.Error(), "api."+bad.key) {
			t.Errorf("%s=%s error = %v", bad.key, bad.value, err)
		}
	}
	raw := fmt.Sprintf("[api]\nexplorer_publisher = \"\"\napp_publishers = [%q]\n", "Demo="+key)
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.ExplorerPublisher != "" || cfg.API.AppPublisherMap()["Demo"] != DefaultExplorerPublisher {
		t.Fatalf("publisher settings = %q, %v", cfg.API.ExplorerPublisher, cfg.API.AppPublishers)
	}
}

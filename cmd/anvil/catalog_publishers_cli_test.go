package main

import (
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestCatalogPublisherSettingsSurfaces(t *testing.T) {
	const signer = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
	path := configCLIBase(t, "")
	for _, tc := range []struct{ key, value string }{
		{"api.explorer_publisher", fmt.Sprintf("%q", signer)},
		{"api.app_publishers", fmt.Sprintf("[%q]", "demo="+signer)},
	} {
		captureStdout(t, func() {
			cmdConfig([]string{"set", "-config", path, tc.key + "=" + tc.value})
		})
		if err := setThroughAdminPatch(t, tc.key, tc.value); err != nil {
			t.Fatalf("settings API refused %s: %v", tc.key, err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.API.ExplorerPublisher != signer || cfg.API.AppPublisherMap()["demo"] != signer {
		t.Fatalf("config set gave publisher settings %q, %v", cfg.API.ExplorerPublisher, cfg.API.AppPublishers)
	}
}

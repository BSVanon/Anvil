package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestGatewayPublicURLIPTrailingDot(t *testing.T) {
	for _, tt := range []struct {
		host, wantAPIHost string
		unlisted          bool
	}{
		{host: "198.51.100.11.", unlisted: true},
		{host: "198.51.100.10."},
		{host: "[2001:DB8:0:0:0:0:0:A.]"},
		{host: "[2001:DB8:0:0:0:0:0:A]"},
		{host: "[2001:DB8::B.]", unlisted: true},
		{host: "[2001:DB8::B]", unlisted: true},
		{host: "Vanity.example.", wantAPIHost: "Vanity.example."},
	} {
		t.Run(tt.host, func(t *testing.T) {
			publicURL := "https://" + tt.host
			input := fmt.Sprintf("[node]\npublic_url = %q\n[gateway]\nenabled = true\napi_ips = [\"198.51.100.10\", \"2001:db8::a\"]\n", publicURL)
			cfg, err := Load(writeTestConfig(t, t.TempDir(), input))
			if tt.unlisted {
				if err == nil || !strings.Contains(err.Error(), "must be listed in gateway.api_ips") {
					t.Fatalf("Load error = %v, want unlisted IP error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Gateway.APIHost != tt.wantAPIHost || cfg.Node.PublicURL != publicURL {
				t.Fatalf("APIHost = %q, PublicURL = %q, want %q and %q", cfg.Gateway.APIHost, cfg.Node.PublicURL, tt.wantAPIHost, publicURL)
			}
		})
	}
}

func TestGatewayRejectsAPIHostDuplicatingAPIIP(t *testing.T) {
	for _, host := range []string{"198.51.100.10.", "[2001:DB8:0:0:0:0:0:A.]", "2001:DB8:0:0:0:0:0:A."} {
		t.Run(host, func(t *testing.T) {
			input := fmt.Sprintf("[gateway]\nenabled = true\napi_host = %q\napi_ips = [\"198.51.100.10\", \"2001:db8::a\"]\n", host)
			_, err := Load(writeTestConfig(t, t.TempDir(), input))
			if err == nil || !strings.Contains(err.Error(), "also listed in gateway.api_ips") {
				t.Fatalf("Load error = %v, want redundant api_host error", err)
			}
		})
	}
}

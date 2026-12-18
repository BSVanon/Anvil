package config

import (
	"strings"
	"testing"
)

func TestGatewayIPTLSConfig(t *testing.T) {
	cfg, err := Parse([]byte("[gateway]\nenabled = true\napi_ips = ['198.51.100.10']\nip_tls = 'acme'"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.IPTLS != "acme" || cfg.Gateway.IPACMEDirectory != "https://acme-v02.api.letsencrypt.org/directory" ||
		cfg.Gateway.IPACMEProfile != "shortlived" || cfg.Gateway.HTTPListen != ":80" {
		t.Fatalf("unexpected IP ACME defaults: %+v", cfg.Gateway)
	}
	for _, tc := range []struct{ settings, key string }{
		{"ip_tls = 'acme'\napi_ips = ['198.51.100.10']", "gateway.enabled"},
		{"ip_tls = 'acme'\nenabled = true\napi_host = 'node.example'", "gateway.api_ips"},
		{"ip_tls = 'acme'\nenabled = true\napi_ips = ['198.51.100.10']\nhttp_listen = ''", "gateway.http_listen"},
		{"ip_tls = 'unknown'", "gateway.ip_tls"},
		{"ip_acme_directory = 'http://ca.example/directory'", "gateway.ip_acme_directory"},
		{"ip_acme_directory = 'https:///directory'", "gateway.ip_acme_directory"},
		{"ip_acme_profile = ''", "gateway.ip_acme_profile"},
		{"ip_acme_profile = 'Mixed'", "gateway.ip_acme_profile"},
	} {
		t.Run(tc.settings, func(t *testing.T) {
			_, err := Parse([]byte("[gateway]\n" + tc.settings))
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error = %v, want %s", err, tc.key)
			}
		})
	}
	cfg, err = Parse([]byte("[gateway]\nhttp_listen = ''"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.IPTLS != "" || cfg.Gateway.HTTPListen != ":80" {
		t.Fatalf("unexpected defaults: ip_tls = %q, http_listen = %q", cfg.Gateway.IPTLS, cfg.Gateway.HTTPListen)
	}
}

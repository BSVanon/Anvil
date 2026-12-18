package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGatewayAPIIPsValidation(t *testing.T) {
	type testCase struct {
		name, entries, wantErr string
		want                   []string
	}
	tests := []testCase{
		{"four public addresses", `["89.144.47.58", "2A0F:85C1:0B73:05DD:0:0:0:000A", "1.1.1.1", "9.9.9.9"]`, "", []string{"89.144.47.58", "2a0f:85c1:b73:5dd::a", "1.1.1.1", "9.9.9.9"}},
		{"duplicate", `["89.144.47.58", "89.144.47.58"]`, "duplicate", nil},
		{"canonical duplicate", `["2A0F:85C1:B73:5DD::A", "2a0f:85c1:b73:5dd::a"]`, "duplicate", nil},
		{"too many", `["1.1.1.1", "1.1.1.2", "1.1.1.3", "1.1.1.4", "1.1.1.5"]`, "at most 4", nil},
	}
	for _, ip := range []string{
		"10.0.0.1", "172.16.0.1", "192.168.0.1", "fd00::1", "100.64.0.1", "100.127.255.254",
		"127.0.0.1", "::1", "169.254.1.1", "fe80::1", "224.0.0.1", "ff02::1",
		"0.0.0.0", "::", "::ffff:89.144.47.58", "2a0f:85c1:b73:5dd::a%eth0", "example.org", "",
	} {
		tests = append(tests, testCase{ip, fmt.Sprintf("[%q]", ip), "public IP literal", nil})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte("[gateway]\napi_ips = " + tt.entries + "\n"))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Parse error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Gateway.APIIPs, tt.want) {
				t.Fatalf("APIIPs = %v, want %v", cfg.Gateway.APIIPs, tt.want)
			}
		})
	}
}

func TestGatewayAPIIPsCanSupplyOnlyIdentity(t *testing.T) {
	cfg, err := Parse([]byte("[gateway]\nenabled = true\napi_ips = [\"89.144.47.58\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.APIHost != "" || cfg.Node.PublicURL != "" {
		t.Fatalf("API host = %q, public URL = %q", cfg.Gateway.APIHost, cfg.Node.PublicURL)
	}
	_, err = Parse([]byte("[gateway]\nenabled = true\n"))
	if err == nil || !strings.Contains(err.Error(), "api_host or api_ips") {
		t.Fatalf("missing identity error = %v", err)
	}
}

func TestGatewayAPIPublicURLAgreement(t *testing.T) {
	for _, tt := range []struct {
		url, apiHost, ips, wantHost, wantErr string
	}{
		{"https://89.144.47.58", "", `["89.144.47.58"]`, "", ""},
		{"https://[2A0F:85C1:0B73:05DD:0:0:0:A]", "vanity.example", `["2a0f:85c1:b73:5dd::a"]`, "vanity.example", ""},
		{"https://89.144.47.58", "", `[]`, "89.144.47.58", ""},
		{"https://[2a0f:85c1:b73:5dd::a]", "", `["89.144.47.58"]`, "", "must be listed"},
		{"https://2a0f:85c1:b73:5dd::1", "", `["2a0f:85c1:b73:5dd::1"]`, "", "public_url"},
		{"http://89.144.47.58", "", `["89.144.47.58"]`, "", "must use https"},
		{"https://api.example", "", `[]`, "api.example", ""},
		{"https://API.example", "api.example", `["89.144.47.58"]`, "api.example", ""},
		{"https://other.example", "api.example", `["89.144.47.58"]`, "", "disagree"},
	} {
		t.Run(tt.url+"/"+tt.apiHost+"/"+tt.wantErr, func(t *testing.T) {
			input := fmt.Sprintf("[node]\npublic_url = %q\n[gateway]\nenabled = true\napi_host = %q\napi_ips = %s\n", tt.url, tt.apiHost, tt.ips)
			cfg, err := Parse([]byte(input))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Parse error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Gateway.APIHost != tt.wantHost || cfg.Node.PublicURL != tt.url {
				t.Fatalf("API host = %q, public URL = %q", cfg.Gateway.APIHost, cfg.Node.PublicURL)
			}
		})
	}
}

func TestStandardNodeIPPublicURLStillLoads(t *testing.T) {
	cfg, err := Parse([]byte("[node]\npublic_url = \"http://89.144.47.58:9333\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.Enabled || cfg.Node.PublicURL != "http://89.144.47.58:9333" {
		t.Fatalf("gateway enabled = %v, public URL = %q", cfg.Gateway.Enabled, cfg.Node.PublicURL)
	}
}

func TestLoadGatewayAPIIPSiteOverlap(t *testing.T) {
	dir := t.TempDir()
	input := "[gateway]\nenabled = true\napi_ips = [\"89.144.47.58\", \"2a0f:85c1:b73:5dd::a\"]\n"
	path := writeTestConfig(t, dir, input)
	for _, tc := range []struct {
		site    string
		overlap bool
	}{
		{"89.144.47.58", true},
		{"2A0F:85C1:0B73:05DD:0:0:0:A", true},
		{"other.example", false},
	} {
		t.Run(tc.site, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "gateway-sites.conf"), []byte("domain "+tc.site+"\n"), 0640); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if tc.overlap {
				if err == nil || !strings.Contains(err.Error(), "must not also be listed as a site") {
					t.Fatalf("Load overlap error = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A gateway without api_ips loads an IP public_url exactly as before api_ips
// existed: no https or listing rule, and the IP host becomes api_host.
func TestGatewayWithoutAPIIPsKeepsIPPublicURL(t *testing.T) {
	for _, tt := range []struct{ url, wantHost string }{
		{"http://127.0.0.1:19971", "127.0.0.1"},
		{"http://89.144.47.58:9333", "89.144.47.58"},
		{"https://89.144.47.58", "89.144.47.58"},
		{"https://[2001:db8::a]:8443", "2001:db8::a"},
		{"https://[2001:db8::a.]", ""}, // refused before api_ips existed too
	} {
		t.Run(tt.url, func(t *testing.T) {
			input := fmt.Sprintf("[node]\npublic_url = %q\n[gateway]\nenabled = true\n", tt.url)
			cfg, err := Parse([]byte(input))
			if tt.wantHost == "" {
				if err == nil {
					t.Fatalf("Parse accepted %q, which never loaded as a gateway identity", tt.url)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if cfg.Gateway.APIHost != tt.wantHost || cfg.Node.PublicURL != tt.url || len(cfg.Gateway.APIIPs) != 0 {
				t.Fatalf("API host = %q, public URL = %q, api_ips = %v", cfg.Gateway.APIHost, cfg.Node.PublicURL, cfg.Gateway.APIIPs)
			}
		})
	}
}

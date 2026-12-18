package main

import (
	"bytes"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestGuidedGatewayIdentityPrompt(t *testing.T) {
	for _, tt := range []struct {
		answer, wantHost string
		wantIPs          []string
	}{
		{"auto", "", []string{"198.51.100.10"}},
		{"198.51.100.11", "", []string{"198.51.100.11"}},
		{"198.51.100.11, 2001:DB8::A", "", []string{"198.51.100.11", "2001:db8::a"}},
		{"api.example", "api.example", nil},
	} {
		t.Run(tt.answer, func(t *testing.T) {
			var out bytes.Buffer
			deps := guidedDeps{
				in: strings.NewReader("\n2\n" + tt.answer + "\n"), out: &out, terminal: true,
				env: func(string) string { return "" },
			}
			answers, err := collectGuidedAnswers(&deps)
			if err != nil {
				t.Fatal(err)
			}
			options, err := applyGuidedAnswers(deployOptions{}, answers, false)
			if err != nil {
				t.Fatal(err)
			}
			ips, err := resolveDeployAPIIPs(options.apiIPs, func() ([]net.Addr, []byte, error) {
				return []net.Addr{&net.IPAddr{IP: net.ParseIP("198.51.100.10")}}, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if options.apiHost != tt.wantHost || !slices.Equal(ips, tt.wantIPs) {
				t.Errorf("api_host = %q, resolved api_ips = %v, want %q and %v", options.apiHost, ips, tt.wantHost, tt.wantIPs)
			}
			if !strings.Contains(out.String(), "domain, IP address(es), or auto") {
				t.Error("gateway identity prompt does not list all three input forms")
			}
		})
	}
}

func TestDoctorGatewayMeshIdentityWording(t *testing.T) {
	for _, tt := range []struct {
		name, host, ipTLS, want string
	}{
		{"IP only", "", "", `gateway IP /mesh route is configured on 443: wss://[2001:db8::a]/mesh (needs gateway.ip_tls = "acme" for an IP certificate)`},
		{"IP ACME", "", "acme", "gateway IP /mesh route is configured on 443: wss://[2001:db8::a]/mesh\n"},
		{"named", "api.example", "", "gateway /mesh is served on 443: wss://api.example/mesh"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.Enabled = true
			cfg.Gateway.HTTPSListen = ":443"
			cfg.Gateway.APIHost = tt.host
			cfg.Gateway.IPTLS = tt.ipTLS
			cfg.Gateway.APIIPs = []string{"2001:db8::a"}
			cfg.Identity.WIF = paymentTestWIF
			out := captureStdout(t, func() { doctorGatewayMeshChecks(cfg) })
			if !strings.Contains(out, tt.want) {
				t.Fatalf("doctor output missing %q:\n%s", tt.want, out)
			}
			if tt.host == "" && strings.Contains(out, "is served on 443") {
				t.Fatalf("doctor reported the IP route as served:\n%s", out)
			}
		})
	}
}

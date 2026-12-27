package doctor

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestAbsentIdentityAndTokenUseNotConfiguredCode(t *testing.T) {
	report := Collect(context.Background(), Inputs{Configured: true, ConfigLoaded: true})
	for _, id := range []string{"identity.wif", "api.auth_token"} {
		result := resultByID(t, report.Results, id)
		if result.Status != StatusWarn || result.Code != CodeNotConfigured {
			t.Errorf("%s = %#v, want warn/not_configured", id, result)
		}
	}
}

func TestRootRowsRejectLocalObservations(t *testing.T) {
	for _, id := range []string{"automatic_update.generation", "automatic_update.node_agreement"} {
		report := Collect(context.Background(), Inputs{
			Configured:   true,
			LocalResults: []Result{{ID: id, Status: StatusOK}},
		})
		if result := resultByID(t, report.Results, id); result.Status != StatusRootOnly {
			t.Errorf("local %s observation produced %#v, want root-only", id, result)
		}
		report = Collect(context.Background(), Inputs{
			Configured:      true,
			RootObservation: []Result{{ID: id, Status: StatusOK}},
		})
		if result := resultByID(t, report.Results, id); result.Status != StatusOK {
			t.Errorf("root %s observation produced %#v, want ok", id, result)
		}
	}
}

func TestGatewayPublicRowsWarnOnlyWhenClosed(t *testing.T) {
	for _, test := range []struct {
		name       string
		namedPeers int
		publishers []string
		unchosen   []string
		want       Status
	}{
		// An open gateway publishes its URL by its defaults, as chosen.
		{name: "open gateway", publishers: []string{"ship_slap_adverts", "public_mesh_view"}, want: StatusOK},
		{name: "closed gateway", namedPeers: 1, publishers: []string{"public_mesh_view"}, unchosen: []string{"public_mesh_view"}, want: StatusWarn},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := Collect(context.Background(), Inputs{
				Configured: true, GatewayEnabled: true, NamedPeerCount: test.namedPeers,
				PublicURLPresent: true, DefaultFallback: true,
				PublicURLPublishers: test.publishers, PublicURLUnchosen: test.unchosen,
			})
			for _, id := range []string{"gateway.public_url", "gateway.default_header_fallback"} {
				if result := resultByID(t, report.Results, id); result.Status != test.want {
					t.Errorf("%s = %#v, want %s", id, result, test.want)
				}
			}
		})
	}
}

func TestGatewayAPIIPResults(t *testing.T) {
	const local = "192.0.2.1"
	const nat = "2001:db8::1"
	const private = "192.168.0.1"
	for _, test := range []struct {
		name        string
		values      []string
		readErr     error
		want        map[string]Status
		wantCode    Code
		wantHealthy bool
	}{
		{"local and NAT", []string{local, nat}, nil, map[string]Status{local: StatusOK, nat: StatusWarn}, "", true},
		{"interfaces unavailable", []string{local}, errors.New("interface read failed"), map[string]Status{local: StatusWarn}, CodeUnavailable, true},
		{"non-public and invalid", []string{private, "invalid"}, errors.New("interface read failed"), map[string]Status{private: StatusFail, "": StatusFail}, "", false},
		{"unconfigured", nil, nil, map[string]Status{"": StatusSkipped}, CodeNotConfigured, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			inputs := gatewayShape(t)
			inputs.APIIPs = test.values
			inputs.GatewayInterfaceIPs = func() ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(local)}, test.readErr
			}
			report := Collect(context.Background(), inputs)
			seen := make(map[string]bool)
			for _, result := range report.Results {
				if result.ID != "gateway.api_ips" {
					continue
				}
				ip, _ := result.Fields["ip"].(string)
				if seen[ip] || result.Status != test.want[ip] || result.Code != test.wantCode {
					t.Errorf("unexpected gateway API IP result: %#v", result)
				}
				seen[ip] = true
			}
			if len(seen) != len(test.want) || report.Healthy != test.wantHealthy {
				t.Fatalf("seen IPs = %v, want %v, healthy = %v, want %v", seen, test.want, report.Healthy, test.wantHealthy)
			}
		})
	}
}

func resultByID(t *testing.T, results []Result, id string) Result {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("result %s is absent", id)
	return Result{}
}

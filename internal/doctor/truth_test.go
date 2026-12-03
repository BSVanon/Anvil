package doctor

import (
	"context"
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
		want       Status
	}{
		{name: "open gateway", want: StatusOK},
		{name: "closed gateway", namedPeers: 1, want: StatusWarn},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := Collect(context.Background(), Inputs{
				Configured: true, GatewayEnabled: true, NamedPeerCount: test.namedPeers,
				PublicURLPresent: true, DefaultFallback: true,
			})
			for _, id := range []string{"gateway.public_url", "gateway.default_header_fallback"} {
				if result := resultByID(t, report.Results, id); result.Status != test.want {
					t.Errorf("%s = %#v, want %s", id, result, test.want)
				}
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

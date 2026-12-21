package doctor

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"
)

func TestSupportedNodeShapesKeepLegacyHealthySemantics(t *testing.T) {
	tests := []struct {
		name         string
		shape        func(*testing.T) Inputs
		wantWarnings []string
		wantHealthy  bool
	}{
		{name: "default standard node", shape: standardShape, wantHealthy: true},
		{name: "node without identity", shape: identitylessShape, wantWarnings: []string{"api.auth_token", "identity.wif"}, wantHealthy: true},
		{name: "fresh deploy before funding", shape: unfundedShape, wantWarnings: []string{"wallet.balance", "wallet.responding"}, wantHealthy: false},
		{name: "correctly working gateway", shape: gatewayShape, wantHealthy: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := Collect(context.Background(), test.shape(t))
			warnings, failures := warningAndFailureRows(report.Results)
			if !slices.Equal(warnings, test.wantWarnings) {
				t.Fatalf("warning rows = %v, want %v", warnings, test.wantWarnings)
			}
			if len(failures) != 0 {
				t.Fatalf("unexpected fail rows: %v", failures)
			}
			if report.Healthy != test.wantHealthy {
				t.Fatalf("healthy = %v, want %v", report.Healthy, test.wantHealthy)
			}
		})
	}
}

func standardShape(t *testing.T) Inputs {
	t.Helper()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	for _, name := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return Inputs{
		Now: func() time.Time { return now }, Configured: true, ConfigLoaded: true,
		Version: "3.9.0", WIFPresent: true, AuthTokenPresent: true,
		WalletConfigured: true, HeaderRulesEnforced: true,
		MeshSeeds: []string{"wss://seed.example/mesh"}, BSVNodes: []string{"peer.example:8333"},
		DataDir: dataDir, CheckOwnership: true, DaemonUID: uint32(os.Geteuid()),
		ContentMode: "all", Resolver: shapeResolver{}, DNSCache: NewDNSCache(),
		StatFS:        func(string) (DiskUsage, error) { return DiskUsage{TotalBytes: 1000, AvailableBytes: 500}, nil },
		Probe:         func(context.Context, string) error { return nil },
		LatestRelease: func(context.Context) (string, error) { return "3.9.0", nil },
		ExternalCache: NewExternalCache(), ChainInfoURL: "https://chain.example/status",
		SeedProbeURLs: func(string) []string { return []string{"https://seed.example/status"} },
		LocalResults:  healthyRuntimeResults(false),
	}
}

func identitylessShape(t *testing.T) Inputs {
	inputs := standardShape(t)
	inputs.WIFPresent = false
	inputs.AuthTokenPresent = false
	inputs.WalletConfigured = false
	inputs.LocalResults = healthyRuntimeResults(true)
	return inputs
}

func unfundedShape(t *testing.T) Inputs {
	inputs := standardShape(t)
	for i := range inputs.LocalResults {
		switch inputs.LocalResults[i].ID {
		case "wallet.balance":
			inputs.LocalResults[i].Status = StatusWarn
			inputs.LocalResults[i].Fields = map[string]any{"satoshis": uint64(0)}
		case "wallet.responding":
			inputs.LocalResults[i].Status = StatusWarn
		}
	}
	return inputs
}

func gatewayShape(t *testing.T) Inputs {
	inputs := standardShape(t)
	inputs.GatewayEnabled = true
	inputs.Mode = "gateway"
	inputs.APIHost = "api.example"
	inputs.SiteHosts = []string{"site.example"}
	inputs.SiteHostsKnown = true
	inputs.HTTPSListen = ":443"
	inputs.HTTPListen = ":80"
	inputs.ACMETOSAccepted = true
	inputs.NamedPeerCount = 1
	inputs.AllowedPeerCount = 1
	inputs.GatewayContentScope = "site"
	inputs.PortBound = func(context.Context, string) bool { return true }
	inputs.TXTLookup = func(context.Context, string) bool { return true }
	inputs.CertificateCache = NewCertificateCache()
	inputs.CertificateState = func(context.Context, string) CertificateState {
		return CertificateState{Present: true, NotAfter: inputs.Now().Add(24 * time.Hour)}
	}
	if err := os.Mkdir(filepath.Join(inputs.DataDir, "acme"), 0700); err != nil {
		t.Fatal(err)
	}
	return inputs
}

func healthyRuntimeResults(withoutWallet bool) []Result {
	results := []Result{
		{ID: "api.reachable", Status: StatusOK}, {ID: "api.cors", Status: StatusOK},
		{ID: "automatic_update.desired_state", Status: StatusOK}, {ID: "automatic_update.generation", Status: StatusOK},
		{ID: "automatic_update.node_agreement", Status: StatusOK}, {ID: "automatic_update.trusted_key", Status: StatusOK},
		{ID: "config.declared_topic", Status: StatusOK}, {ID: "envelope.store", Status: StatusOK},
		{ID: "headers.checkpoint", Status: StatusOK}, {ID: "headers.height", Status: StatusOK, Fields: map[string]any{"height": 100}},
		{ID: "headers.prev_hash_mismatch", Status: StatusOK}, {ID: "headers.rules_damage", Status: StatusOK},
		{ID: "headers.sync_lag", Status: StatusOK, Fields: map[string]any{"seconds": 1}},
		{ID: "mesh.live_peers", Status: StatusOK, Fields: map[string]any{"count": 1}},
		{ID: "overlay.lookup_notify", Status: StatusOK, Fields: map[string]any{"count": 0}},
		{ID: "spv.invalid", Status: StatusOK, Fields: map[string]any{"count": 0}},
		{ID: "spv.proofs_stored", Status: StatusOK, Fields: map[string]any{"count": 1}},
		{ID: "status.warning", Status: StatusOK},
	}
	if !withoutWallet {
		results = append(results,
			Result{ID: "wallet.responding", Status: StatusOK},
			Result{ID: "wallet.outputs", Status: StatusOK, Fields: map[string]any{"count": 1}},
			Result{ID: "wallet.balance", Status: StatusOK, Fields: map[string]any{"satoshis": uint64(1)}},
		)
	}
	return results
}

type shapeResolver struct{}

func (shapeResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("192.0.2.20")}}, nil
}
func (shapeResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	return host + ".", nil
}

func warningAndFailureRows(results []Result) ([]string, []string) {
	warnings, failures := []string{}, []string{}
	for _, result := range results {
		row := result.ID
		if item := resultItem(result); item != "" {
			row += "[" + item + "]"
		}
		switch result.Status {
		case StatusWarn:
			warnings = append(warnings, row)
		case StatusFail:
			failures = append(failures, row)
		}
	}
	sort.Strings(warnings)
	sort.Strings(failures)
	return warnings, failures
}

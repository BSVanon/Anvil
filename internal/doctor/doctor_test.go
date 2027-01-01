package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestManifestIsUniqueDottedAndSanitizerRejectsPoison(t *testing.T) {
	const poison = "merchant-copper-7193"
	seen := make(map[string]bool)
	for _, def := range Manifest() {
		if seen[def.ID] {
			t.Fatalf("duplicate manifest id %q", def.ID)
		}
		seen[def.ID] = true
		if !strings.Contains(def.ID, ".") {
			t.Errorf("id %q is not dotted", def.ID)
		}
		fields := make(map[string]any, len(def.Fields)+1)
		for _, field := range def.Fields {
			fields[field.Name] = poison
		}
		fields["not_allowed"] = poison
		result, ok := SanitizeResult(Result{ID: def.ID, Status: StatusOK, Summary: poison + " /tmp/private", Fields: fields})
		if !ok {
			t.Fatalf("manifest id %q was rejected", def.ID)
		}
		wire, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), poison) || strings.Contains(string(wire), "/tmp/private") {
			t.Errorf("%s leaked poisoned result: %s", def.ID, wire)
		}
	}
}

func TestPublicSummaryRejectsCredentialedURLsAndCommands(t *testing.T) {
	for _, unsafe := range []string{
		"see (https://user:pass@example.test/path?credential=value)",
		"run sudo systemctl restart unit", "repair with anvil doctor --yes",
	} {
		if got := PublicSummary(unsafe); got != "details redacted" {
			t.Errorf("PublicSummary(%q) = %q", unsafe, got)
		}
	}
}

func TestCollectDiskCertificateAndStatusMapping(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	for _, name := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	report := Collect(context.Background(), Inputs{
		Now: func() time.Time { return now }, Configured: true, ConfigLoaded: true,
		Version: "3.9.0", WIFPresent: true, AuthTokenPresent: true,
		HeaderRulesEnforced: true, DataDir: dataDir, TxFolder: "/outside/unreadable", GatewayEnabled: true,
		APIHost: "api.example", SiteHosts: []string{"site.example"},
		Resolver: staticResolver{}, DNSCache: NewDNSCache(),
		StatFS: func(path string) (DiskUsage, error) {
			if path == dataDir {
				return DiskUsage{TotalBytes: 1000, AvailableBytes: 250}, nil
			}
			return DiskUsage{}, errors.New("raw-error-text-sentinel")
		},
		CertificateState: func(_ context.Context, host string) CertificateState {
			return CertificateState{Present: host == "api.example", NotAfter: now.Add(time.Hour), LastError: "raw-error-text-sentinel"}
		},
		CertificateCache: NewCertificateCache(),
		LocalResults: []Result{
			{ID: "wallet.responding", Status: StatusFail, Summary: "fixture failure"},
			{ID: "content.scoped_empty", Status: StatusSkipped, Summary: "fixture skip"},
		},
		RootObservation: []Result{{ID: "systemd.service_active", Status: StatusOK, Summary: "root observed the service"}},
	})
	if report.Healthy {
		t.Fatal("report with an injected fail is healthy")
	}
	wire, _ := json.Marshal(report)
	if strings.Contains(string(wire), dataDir) || strings.Contains(string(wire), "raw-error-text-sentinel") {
		t.Fatalf("report leaked a path or raw error: %s", wire)
	}
	assertResult(t, report.Results, "disk.space", "data_dir", StatusOK)
	assertResult(t, report.Results, "disk.space", "tx_folder", StatusWarn)
	assertResult(t, report.Results, "gateway.certificate", "api.example", StatusWarn)
	assertResult(t, report.Results, "gateway.certificate", "site.example", StatusWarn)
	assertResult(t, report.Results, "wallet.responding", "", StatusFail)
	assertResult(t, report.Results, "content.scoped_empty", "", StatusSkipped)
	assertResult(t, report.Results, "process.orphan", "", StatusRootOnly)
	assertResult(t, report.Results, "systemd.service_active", "", StatusOK)
}

func TestDNSBoundsCachesAndServesStale(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	resolver := &countingResolver{}
	hosts := make([]string, 40)
	for i := range hosts {
		hosts[i] = "site" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".example"
	}
	cache := NewDNSCache()
	first := dnsResults("api.example", hosts, resolver, cache, now, context.Background())
	if resolver.maxIP > dnsParallelism {
		t.Fatalf("concurrent host lookups = %d, want <= %d", resolver.maxIP, dnsParallelism)
	}
	if got := countHostResults(first); got != dnsHostLimit {
		t.Fatalf("host results = %d, want %d", got, dnsHostLimit)
	}
	if !hasOmittedWarning(first) {
		t.Fatal("host overflow warning is absent")
	}
	calls := resolver.ipCalls
	_ = dnsResults("api.example", hosts, resolver, cache, now.Add(30*time.Second), context.Background())
	if resolver.ipCalls != calls {
		t.Fatalf("fresh cache performed %d extra lookups", resolver.ipCalls-calls)
	}
	resolver.mu.Lock()
	resolver.fail = true
	resolver.mu.Unlock()
	stale := dnsResults("api.example", hosts, resolver, cache, now.Add(61*time.Second), context.Background())
	if !allHostResultsStale(stale) {
		t.Fatal("failed refresh did not serve the prior report as stale")
	}
	txt := txtResults(context.Background(), []string{"missing.example", "ready.example"}, func(_ context.Context, host string) bool {
		return host == "ready.example"
	})
	assertResult(t, txt, "gateway.ordfs_txt", "ready.example", StatusOK)
	assertResult(t, txt, "gateway.ordfs_txt", "missing.example", StatusWarn)
}

func TestRenewalErrorCodesAreDocumented(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "API_REFERENCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range RenewalErrorCodes {
		if !strings.Contains(string(reference), "`"+code+"`") {
			t.Errorf("renewal error code %q is missing from API_REFERENCE.md", code)
		}
	}
	for _, def := range Manifest() {
		if !strings.Contains(string(reference), "`"+def.ID+"`") {
			t.Errorf("manifest id %q is missing from API_REFERENCE.md", def.ID)
		}
	}
}

func TestCollectCoversManifestAndPreservesAllStatuses(t *testing.T) {
	report := Collect(context.Background(), Inputs{LocalResults: []Result{
		{ID: "api.reachable", Status: StatusOK, Summary: "ok fixture"},
		{ID: "api.cors", Status: StatusWarn, Summary: "warn fixture"},
		{ID: "config.declared_topic", Status: StatusFail, Summary: "fail fixture"},
		{ID: DeclaredAdvertRetentionID, Status: StatusWarn, Summary: "retention fixture",
			Fields: map[string]any{"topic": "tm_neutral", "refusal_code": "invalid"}},
		{ID: "content.scoped_empty", Status: StatusSkipped, Summary: "skip fixture"},
		{ID: lookupIndexIncompleteID, Status: StatusWarn, Code: codeLookupIndexIncomplete},
		{ID: IndexCompletionPendingID, Status: StatusWarn, Code: codeIndexCompletionPending, Fields: map[string]any{"count": 1}},
		IndexCompletionAbandonmentResult(1, 0),
		{ID: NodePostID, Status: StatusFail, Code: "journal_blocked"},
		{ID: CertGatePaymentsID, Status: StatusOK, Fields: map[string]any{"paths": 1, "ready": true}},
		{ID: RestartScheduledID, Status: StatusOK, Fields: map[string]any{"due_at": "2026-12-23T03:00:00Z"}},
		{ID: OpsAlertWebhookID, Status: StatusSkipped, Code: CodeNotConfigured, Fields: map[string]any{"state": OpsStateOff}},
		{ID: GatewaySiteConfigID, Status: StatusWarn, Fields: map[string]any{"host": "site.example", "code": "header_invalid", "count": 1}},
		{ID: PeerSilenceID, Status: StatusOK, Fields: map[string]any{"watched": 1, "silent": 0}},
		WatchSiteVersion("site.example", "baseline", "", 0, 0, false, ""),
		WatchSiteConfig("site.example", "header_dropped", 0, 0),
		{ID: RootObservationID, Status: StatusOK, Fields: map[string]any{"age_seconds": 60}},
		{ID: NetworkID, Status: StatusWarn, Fields: map[string]any{"network": "testnet", "providers_off": []string{"bananablocks"}}},
	}})
	byID := make(map[string][]Result)
	for _, result := range report.Results {
		byID[result.ID] = append(byID[result.ID], result)
	}
	for _, def := range Manifest() {
		if len(byID[def.ID]) == 0 {
			t.Errorf("manifest id %q is absent from the report", def.ID)
		}
		if def.RootOnly && byID[def.ID][0].Status != StatusRootOnly {
			t.Errorf("privileged id %q = %s, want root-only", def.ID, byID[def.ID][0].Status)
		}
	}
	for id, want := range map[string]Status{
		"api.reachable": StatusOK, "api.cors": StatusWarn,
		"config.declared_topic": StatusFail, "content.scoped_empty": StatusSkipped, NodePostID: StatusFail,
		DeclaredAdvertRetentionID: StatusWarn, GatewaySiteConfigID: StatusWarn, lookupIndexIncompleteID: StatusWarn,
		IndexCompletionAbandonedID: StatusWarn, WatchSiteConfigID: StatusFail,
	} {
		if got := byID[id][0].Status; got != want {
			t.Errorf("%s status = %s, want %s", id, got, want)
		}
	}
}

func TestConfiguredUnavailableCheckUsesClosedReason(t *testing.T) {
	unconfigured := Collect(context.Background(), Inputs{})
	configured := Collect(context.Background(), Inputs{Configured: true})
	assertResult(t, unconfigured.Results, "automatic_update.desired_state", "", StatusSkipped)
	assertResultCode(t, configured.Results, "automatic_update.desired_state", StatusSkipped, CodeUnavailable)
	assertResult(t, configured.Results, "automatic_update.units", "", StatusRootOnly)
}

func TestExternalProbesCacheSuccessAndFailure(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cache := NewExternalCache()
	probeCalls, latestCalls := 0, 0
	inputs := Inputs{
		Now: func() time.Time { return now }, Version: "3.9.0", Configured: true,
		MeshSeeds: []string{"wss://seed.example/mesh"},
		Probe: func(_ context.Context, endpoint string) error {
			probeCalls++
			if strings.Contains(endpoint, "chain") {
				return errors.New("unavailable")
			}
			return nil
		},
		LatestRelease: func(context.Context) (string, error) {
			latestCalls++
			return "v3.9.1", nil
		},
		ExternalCache: cache, ARCEnabled: true, ARCPolicyURL: "https://arc.example/policy",
		ChainInfoURL:  "https://chain.example/info",
		SeedProbeURLs: func(string) []string { return []string{"https://seed.example/status"} },
	}
	first := Collect(context.Background(), inputs)
	second := Collect(context.Background(), inputs)
	if latestCalls != 1 || probeCalls != 3 {
		t.Fatalf("cached calls: latest=%d probe=%d, want 1 and 3", latestCalls, probeCalls)
	}
	assertResult(t, first.Results, "version.latest_release", "", StatusWarn)
	assertResult(t, first.Results, "arc.policy", "", StatusOK)
	assertResult(t, first.Results, "whatsonchain.chain_info", "", StatusWarn)
	assertResult(t, second.Results, "mesh.seed", "seed.example", StatusOK)
}

func assertResultCode(t *testing.T, results []Result, id string, status Status, code Code) {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			if result.Status != status || result.Code != code {
				t.Fatalf("%s = %s/%s, want %s/%s", id, result.Status, result.Code, status, code)
			}
			return
		}
	}
	t.Fatalf("result %s is absent", id)
}

func assertResult(t *testing.T, results []Result, id, item string, status Status) {
	t.Helper()
	for _, result := range results {
		if result.ID == id && (item == "" || resultItem(result) == item) {
			if result.Status != status {
				t.Fatalf("%s[%s] status = %s, want %s", id, item, result.Status, status)
			}
			return
		}
	}
	t.Fatalf("result %s[%s] is absent", id, item)
}

type staticResolver struct{}

func (staticResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if host == "api.example" || host == "site.example" {
		return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
	}
	return nil, errors.New("unavailable")
}
func (staticResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	return host + ".", nil
}

type countingResolver struct {
	mu                sync.Mutex
	ipCalls, activeIP int
	maxIP             int
	fail              bool
}

func (r *countingResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	r.mu.Lock()
	r.ipCalls++
	r.activeIP++
	if r.activeIP > r.maxIP {
		r.maxIP = r.activeIP
	}
	fail := r.fail
	r.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(time.Millisecond):
	}
	r.mu.Lock()
	r.activeIP--
	r.mu.Unlock()
	if fail {
		return nil, errors.New("unavailable")
	}
	return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
}

func (r *countingResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	r.mu.Lock()
	fail := r.fail
	r.mu.Unlock()
	if fail {
		return "", errors.New("unavailable")
	}
	return host + ".", nil
}

func countHostResults(results []Result) int {
	count := 0
	for _, result := range results {
		if _, ok := result.Fields["host"]; ok {
			count++
		}
	}
	return count
}

func hasOmittedWarning(results []Result) bool {
	for _, result := range results {
		if result.Fields["omitted_count"] != nil {
			return true
		}
	}
	return false
}

func allHostResultsStale(results []Result) bool {
	for _, result := range results {
		if _, host := result.Fields["host"]; host && result.Fields["stale"] != true {
			return false
		}
	}
	return true
}

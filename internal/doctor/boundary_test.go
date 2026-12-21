package doctor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTypedFieldSchemaRejectsWholeMalformedResult(t *testing.T) {
	tests := []Result{
		{ID: "dns.resolution", Status: StatusOK, Fields: map[string]any{"host": true}},
		{ID: "gateway.certificate", Status: StatusOK, Fields: map[string]any{"not_after": 7}},
		{ID: "gateway.enabled", Status: StatusOK, Fields: map[string]any{"enabled": "label"}},
		{ID: "content.serving", Status: StatusOK, Fields: map[string]any{"mode": "unexpected"}},
		{ID: "wallet.outputs", Status: StatusOK, Fields: map[string]any{"count": 1, "extra": true}},
	}
	for _, input := range tests {
		result, ok := SanitizeResult(input)
		if !ok {
			t.Fatalf("known ID %s was omitted", input.ID)
		}
		if result.Status != StatusWarn || result.Code != CodeInvalidResult || result.Fields != nil {
			t.Errorf("%s malformed result = %#v", input.ID, result)
		}
	}
}

func TestReportBoundaryRedactsKnownSecretsAndCommonEncodings(t *testing.T) {
	secret := rand.Text() + "!?"
	digest := sha256.Sum256([]byte(secret))
	queryEscaped := url.QueryEscape(secret)
	pathEscaped := url.PathEscape(secret)
	if queryEscaped == secret || pathEscaped == secret {
		t.Fatal("punctuation-bearing test secret was not URL encoded")
	}
	variants := []string{
		secret,
		hex.EncodeToString([]byte(secret)),
		queryEscaped,
		lowerPercentEscapes(queryEscaped),
		pathEscaped,
		lowerPercentEscapes(pathEscaped),
		base64.StdEncoding.EncodeToString([]byte(secret)),
		base64.RawStdEncoding.EncodeToString([]byte(secret)),
		base64.URLEncoding.EncodeToString([]byte(secret)),
		base64.RawURLEncoding.EncodeToString([]byte(secret)),
		hex.EncodeToString(digest[:]),
		"sha256:" + hex.EncodeToString(digest[:]),
	}
	for _, variant := range variants {
		report := Collect(context.Background(), Inputs{
			KnownSecrets: []string{secret},
			LocalResults: []Result{{ID: "status.warning", Status: StatusWarn, Summary: variant, Fields: map[string]any{"item": variant}}},
		})
		var found *Result
		for i := range report.Results {
			if report.Results[i].ID == "status.warning" {
				found = &report.Results[i]
				break
			}
		}
		if found == nil || found.Code != CodeRedacted || found.Fields != nil {
			t.Fatalf("variant %q was not replaced: %#v", variant, found)
		}
		wire, _ := json.Marshal(report)
		if strings.Contains(string(wire), variant) || strings.Contains(string(wire), secret) {
			t.Fatalf("secret variant leaked: %s", wire)
		}
	}

	short := strings.ToLower(rand.Text()[:1]) + "-x"
	for _, input := range []Result{
		{ID: "status.warning", Status: StatusWarn, Fields: map[string]any{"item": short}},
		{ID: "status.warning", Status: StatusWarn, Summary: "provider rejected " + short},
	} {
		result, _ := sanitizeResult(input, secretVariants([]string{short}))
		if result.Code != CodeRedacted {
			t.Fatalf("short whole-token secret was not redacted: %#v", result)
		}
	}
	notSecret, _ := sanitizeResult(Result{
		ID: "status.warning", Status: StatusWarn,
		Fields: map[string]any{"item": "prefix" + short + "suffix"},
	}, secretVariants([]string{short}))
	if notSecret.Code == CodeRedacted {
		t.Fatalf("short secret matched as a substring: %#v", notSecret)
	}
}

func lowerPercentEscapes(value string) string {
	bytes := []byte(value)
	for i := 0; i+2 < len(bytes); i++ {
		if bytes[i] != '%' {
			continue
		}
		for j := i + 1; j <= i+2; j++ {
			if bytes[j] >= 'A' && bytes[j] <= 'F' {
				bytes[j] += 'a' - 'A'
			}
		}
		i += 2
	}
	return string(bytes)
}

func TestEveryCollectorDropsRealisticSentinelsAndPaths(t *testing.T) {
	secret := rand.Text()
	const sentinel = "dial tcp 203.0.113.1:443: connect: connection refused"
	dataDir := t.TempDir()
	for _, name := range []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs"} {
		if err := os.Mkdir(filepath.Join(dataDir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	report := Collect(context.Background(), Inputs{
		Now: func() time.Time { return now }, Configured: true, ConfigLoaded: true,
		Version: "3.9.0", WIFPresent: true, AuthTokenPresent: true, WalletConfigured: true,
		HeaderRulesEnforced: true, DataDir: dataDir, ContentMode: "all",
		MeshSeeds: []string{"wss://seed.example/" + secret},
		BSVNodes:  []string{"user:" + secret + "@peer.example:8333/path"},
		StatFS:    func(string) (DiskUsage, error) { return DiskUsage{}, errors.New(sentinel) },
		Resolver:  sentinelResolver{err: errors.New(sentinel)}, DNSCache: NewDNSCache(),
		Probe:         func(context.Context, string) error { return errors.New(sentinel) },
		LatestRelease: func(context.Context) (string, error) { return "", errors.New(sentinel) },
		ExternalCache: NewExternalCache(), ChainInfoURL: "https://chain.example/" + secret,
		SeedProbeURLs: func(string) []string { return []string{"https://seed.example/status?key=" + secret} },
		KnownSecrets:  []string{secret},
		LocalResults: []Result{
			{ID: "status.warning", Status: StatusWarn, Summary: sentinel + " " + dataDir, Fields: map[string]any{"item": dataDir}},
			{ID: "config.declared_topic", Status: StatusFail, Summary: sentinel, Fields: map[string]any{"item": filepath.Join(dataDir, "topic.json"), "code": secret}},
		},
	})
	wire, _ := json.Marshal(report)
	for _, forbidden := range []string{secret, sentinel, dataDir, "user:"} {
		if strings.Contains(string(wire), forbidden) {
			t.Fatalf("collector report leaked %q: %s", forbidden, wire)
		}
	}
}

func TestSummariesAreFixedAtTheBoundary(t *testing.T) {
	left, _ := SanitizeResult(Result{ID: "api.reachable", Status: StatusWarn, Summary: "first opaque failure"})
	right, _ := SanitizeResult(Result{ID: "api.reachable", Status: StatusWarn, Summary: "completely different response"})
	if left.Summary != right.Summary || left.Summary != fixedSummary(StatusWarn) {
		t.Fatalf("summaries are not fixed: %q and %q", left.Summary, right.Summary)
	}
}

func TestDNSCancellationLeavesNoLookupGoroutine(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	resolver := &lifecycleResolver{}
	cache := NewDNSCache()
	_ = dnsResults("api.example", []string{"site.example"}, resolver, cache, now, context.Background())
	resolver.block.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	results := dnsResults("api.example", []string{"site.example"}, resolver, cache, now.Add(61*time.Second), ctx)
	if resolver.active.Load() != 0 {
		t.Fatalf("%d DNS lookup goroutines survived the report", resolver.active.Load())
	}
	if !allHostResultsStale(results) {
		t.Fatal("canceled refresh did not fall back to stale DNS state")
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer timeoutCancel()
	timedOut := dnsResults("other.example", nil, resolver, NewDNSCache(), now, timeoutCtx)
	if resolver.active.Load() != 0 {
		t.Fatalf("%d DNS lookup goroutines survived the timeout result", resolver.active.Load())
	}
	if len(timedOut) != 1 || timedOut[0].Code != CodeTimeout {
		t.Fatalf("canceled cold lookup = %#v, want timeout code", timedOut)
	}
}

func TestCertificateErrorMappingCoversEveryClassAndUnknown(t *testing.T) {
	tests := map[string]string{
		"challenge forbidden": "authorization", "bad config": "configuration",
		"TLS connect failed": "connection", "DNS no such host": "dns",
		"rate limit exceeded": "rate_limited", "permission denied on write": "storage",
		"context deadline exceeded": "timeout", "issuance refused for an unclassified reason": "unknown",
	}
	for raw, want := range tests {
		if got := RenewalErrorCode(raw); got != want {
			t.Errorf("RenewalErrorCode(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestDocumentedCertificateCodeSetIsExact(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "API_REFERENCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	marker := "`gateway.certificate.last_renewal_error` is a stable code"
	after := strings.SplitN(string(reference), marker, 2)
	if len(after) != 2 {
		t.Fatal("certificate code table marker is absent")
	}
	documented := make([]string, 0, len(RenewalErrorCodes))
	for _, line := range strings.Split(after[1], "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		parts := strings.Split(line, "`")
		if len(parts) >= 3 {
			documented = append(documented, parts[1])
		}
		if len(documented) == len(RenewalErrorCodes) {
			break
		}
	}
	want := append([]string(nil), RenewalErrorCodes...)
	sort.Strings(documented)
	sort.Strings(want)
	if !reflect.DeepEqual(documented, want) {
		t.Fatalf("documented certificate codes = %v, want %v", documented, want)
	}
}

func TestManifestAndDocumentationHaveTheSameFieldSchemas(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "API_REFERENCE.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range Manifest() {
		if def.Applicability == "" || def.StatusRule == "" || def.FallbackCode == "" {
			t.Errorf("definition %s is not executable: %#v", def.ID, def)
		}
		for _, field := range def.Fields {
			if field.Name == "" || field.Type == "" {
				t.Errorf("definition %s has an incomplete field schema: %#v", def.ID, field)
			}
		}
	}
	text := string(reference)
	start := strings.Index(text, "| ID | Fields | Status rule |")
	if generated := strings.Index(text, "| ID | Applicability | Fields | Status rule |"); generated >= 0 {
		start = generated
	}
	end := strings.Index(text, "\n\n`gateway.certificate.last_renewal_error`")
	if start < 0 || end < start {
		t.Fatal("doctor contract table markers are absent")
	}
	if got, want := text[start:end], doctorDocumentationTable(); got != want {
		index := 0
		for index < len(got) && index < len(want) && got[index] == want[index] {
			index++
		}
		t.Fatalf("doctor documentation table does not equal the generated contract at byte %d (got length %d, want %d): got %q, want %q", index, len(got), len(want), got[index:min(index+80, len(got))], want[index:min(index+80, len(want))])
	}
	for _, code := range standardReasonCodes {
		if !strings.Contains(string(reference), "`"+string(code)+"`") && !strings.Contains(string(reference), `"`+string(code)+`"`) {
			t.Errorf("reason code %s is absent from the doctor documentation", code)
		}
	}
}

func doctorDocumentationTable() string {
	var table strings.Builder
	table.WriteString("| ID | Applicability | Fields | Status rule |\n")
	table.WriteString("|---|---|---|---|\n")
	for _, def := range Manifest() {
		fields := make([]string, 0, len(def.Fields))
		for _, field := range def.Fields {
			kind := string(field.Type)
			if field.Nullable {
				kind += "?"
			}
			if len(field.Enum) > 0 {
				kind += "{" + strings.Join(field.Enum, ",") + "}"
			}
			fields = append(fields, "`"+field.Name+":"+kind+"`")
		}
		fieldCell := "—"
		if len(fields) > 0 {
			fieldCell = strings.Join(fields, ", ")
		}
		table.WriteString("| `" + def.ID + "` | " + def.Applicability + " | " + fieldCell + " | " + def.StatusRule + " |\n")
	}
	return strings.TrimSuffix(table.String(), "\n")
}

type sentinelResolver struct{ err error }

func (r sentinelResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return nil, r.err
}
func (r sentinelResolver) LookupCNAME(context.Context, string) (string, error) {
	return "not an address " + r.err.Error(), r.err
}

type lifecycleResolver struct {
	active atomic.Int32
	block  atomic.Bool
}

func (r *lifecycleResolver) LookupIPAddr(ctx context.Context, _ string) ([]net.IPAddr, error) {
	r.active.Add(1)
	defer r.active.Add(-1)
	if r.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []net.IPAddr{{IP: net.ParseIP("192.0.2.30")}}, nil
}
func (r *lifecycleResolver) LookupCNAME(ctx context.Context, host string) (string, error) {
	r.active.Add(1)
	defer r.active.Add(-1)
	if r.block.Load() {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return host + ".", nil
}

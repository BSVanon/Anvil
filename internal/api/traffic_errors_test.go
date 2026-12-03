package api

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
)

// The public routes carry numbers and fixed vocabulary, never a raw error:
// the SPV last_error and failure_by_reason come from the validator's fixed
// messages and reason codes, and headers.sync.last_error from the fixed
// text in internal/headers (publicErrorText).
func TestPublicStatusRoutesCarryNoErrorText(t *testing.T) {
	const rawSync = "dial tcp 10.1.2.3:8333: open /var/lib/anvil/headers/CURRENT: permission denied"
	srv, _ := trafficServer(t, true, gossip.NewManager(gossip.ManagerConfig{}))
	srv.validator = spv.NewValidator(failingSPVTracker{})
	srv.headerSyncStatus = func() headers.SyncStats { return headers.SyncStats{LastError: rawSync} }
	if _, err := srv.validator.ValidateBEEF(context.Background(), buildTestBEEF(t)); err != nil {
		t.Fatal(err)
	}
	full := srv.validator.Stats()
	if full.LastError == "" || len(full.FailureByReason) == 0 {
		t.Fatalf("test setup recorded no failure: %+v", full)
	}
	fixedReasons := map[string]bool{"empty_input": true, "parse_beef": true, "too_complex": true, "refused": true,
		"parse_transaction": true, "verify_error": true, "root_mismatch": true}
	for reason := range full.FailureByReason {
		if !fixedReasons[reason] {
			t.Fatalf("failure reason %q is outside the fixed vocabulary", reason)
		}
	}
	for _, path := range []string{"/status", "/stats"} {
		for _, operator := range []bool{false, true} {
			_, body := getBody(t, srv, path, operator)
			for _, banned := range []string{privateSPVDetail, "/var/lib", "10.1.2.3", "permission denied", "denied"} {
				if strings.Contains(body, banned) {
					t.Fatalf("%s (operator=%v) carries error text %q: %s", path, operator, banned, body)
				}
			}
			has := strings.Contains(body, `"last_error":"BEEF verification: BEEF did not verify"`)
			if has != operator {
				t.Fatalf("%s (operator=%v) fixed SPV last_error present = %v: %s", path, operator, has, body)
			}
		}
	}
}

// On open, closed and unlisted nodes alike, the public /status and /stats
// carry numbers only: no address or URL-shaped string, no header sync
// source beyond its kind, and no live SPV timing. The operator view keeps
// the full values.
func TestPublicStatusRoutesCarryNumbersOnly(t *testing.T) {
	_, member := topologyKey(t)
	managers := map[string]*gossip.Manager{
		"open":     gossip.NewManager(gossip.ManagerConfig{}),
		"closed":   gossip.NewManager(gossip.ManagerConfig{AllowedPeers: []string{member}}),
		"unlisted": gossip.NewManager(gossip.ManagerConfig{Unlisted: true}),
	}
	addressShaped := regexp.MustCompile(`https?://|[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+:[0-9]{2,5}`)
	for name, manager := range managers {
		t.Run(name, func(t *testing.T) {
			srv, _ := trafficServer(t, true, manager)
			srv.validator = spv.NewValidator(failingSPVTracker{})
			if _, err := srv.validator.ValidateBEEF(context.Background(), buildTestBEEF(t)); err != nil {
				t.Fatal(err)
			}
			if srv.validator.Stats().LastValidatedAt == "" {
				t.Fatal("test setup recorded no validation time")
			}
			sources := []string{"seed.example.net:8333", "mesh:https://peer.example.org", ""}
			for _, source := range sources {
				srv.headerSyncStatus = func() headers.SyncStats { return headers.SyncStats{LastSource: source} }
				for _, path := range []string{"/status", "/stats"} {
					_, body := getBody(t, srv, path, false)
					if m := addressShaped.FindString(body); m != "" {
						t.Fatalf("public %s carries an address-shaped string %q (source %q): %s", path, m, source, body)
					}
					if strings.Contains(body, "last_validated_at") || strings.Contains(body, `"total"`) || strings.Contains(body, "validations") {
						t.Fatalf("public %s carries live SPV timing: %s", path, body)
					}
					want := map[string]string{"seed.example.net:8333": "p2p", "mesh:https://peer.example.org": "mesh", "": "none"}[source]
					if !strings.Contains(body, `"last_source":"`+want+`"`) {
						t.Fatalf("public %s last_source is not %q: %s", path, want, body)
					}
					_, op := getBody(t, srv, path, true)
					if !strings.Contains(op, "last_validated_at") || (source != "" && !strings.Contains(op, source)) {
						t.Fatalf("operator %s lost the full values: %s", path, op)
					}
				}
			}
		})
	}
}

// The public spv section carries nothing that moves with traffic: one real
// validation leaves it byte-identical, and no validation count, timing or
// stored-proof count appears in it. The operator view shows the counts.
func TestPublicSPVSectionDoesNotMoveWithValidations(t *testing.T) {
	srv, _ := trafficServer(t, true, gossip.NewManager(gossip.ManagerConfig{}))
	srv.validator = spv.NewValidator(failingSPVTracker{})
	srv.spvProofSource = "arc+woc-fallback"
	spvSection := func(path string, operator bool) string {
		t.Helper()
		_, body := getBody(t, srv, path, operator)
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		return string(doc["spv"])
	}
	for _, path := range []string{"/status", "/stats"} {
		before := spvSection(path, false)
		if before == "" || !strings.Contains(before, "arc+woc-fallback") {
			t.Fatalf("public %s lost the proof source: %q", path, before)
		}
		if _, err := srv.validator.ValidateBEEF(context.Background(), buildTestBEEF(t)); err != nil {
			t.Fatal(err)
		}
		after := spvSection(path, false)
		if before != after {
			t.Fatalf("public %s spv section moved with a validation:\nbefore %s\nafter  %s", path, before, after)
		}
		for _, banned := range []string{"valid", "invalid", "by_confidence", "failure_by_reason", "last_error", "proofs_stored", "total"} {
			if strings.Contains(after, banned) {
				t.Fatalf("public %s spv section carries %q: %s", path, banned, after)
			}
		}
		op := spvSection(path, true)
		for _, want := range []string{`"validations"`, `"invalid"`, `"total"`, `"last_validated_at"`} {
			if !strings.Contains(op, want) {
				t.Fatalf("operator %s spv section lost %s: %s", path, want, op)
			}
		}
	}
}

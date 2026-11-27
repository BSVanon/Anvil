package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/certgate"
)

// These tests drive the certificate gate's spend checks through main's own
// startup wiring (spend_verify_wire.go, certgate_wire.go,
// messaging_privacy.go) against a persisted private-home admission, every
// provider a local stub and every outside call refused and recorded. They
// fail if a startup check runs before the spend watch has the one shared
// verifier and the provider list: without the providers it asks its
// built-in WhatsOnChain client, which the guard records; without the
// verifier no claimed spend, genuine or not, can count.

var startupModes = []string{"strict", "lazy"}

// TestStartupReconcileVerifiesEveryClaimedSpend runs main's startup order
// (pinned by TestMainBuildsTheSpendVerifierBeforeTheFirstReconcile):
// buildTxSources, newSpendVerification and wireCertificateGate; the first
// reconcile pass, buildStartupMessagingPolicy, which main runs before the
// mesh starts; then api.NewServer, whose own pass follows, and
// attachSpendVerification. Already in the first pass a genuine spend of
// the member's revocation outpoint revokes the member in either mode,
// recording its cutoff, while no hostile claim revokes it, or even fails
// its check (the review's exp A3 revoked a valid member here); and the
// claim was asked of the configured providers alone. GET /status then
// counts each hostile claim as unverifiable, naming the provider.
func TestStartupReconcileVerifiesEveryClaimedSpend(t *testing.T) {
	for _, mode := range startupModes {
		for _, c := range startupCases() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				n := newStartupNode(t, mode, c)
				w := n.wire(t)
				policy := buildStartupMessagingPolicy(n.cfg, nil, nil, n.store, w.gate, quietLogger)
				if policy.PrivateHomes == nil {
					t.Fatal("private homes are not configured")
				}
				n.requireOutcome(t, policy.PrivateHomes, w.gate, c, "the first reconcile pass")
				if n.stub.spent() == 0 {
					t.Fatal("the first reconcile pass asked no provider")
				}
				if outside := n.calls.spentLookups(); len(outside) != 0 {
					t.Fatalf("the first reconcile pass asked the built-in spent-status client: %v", outside)
				}

				srv := n.apiServer(w, policy, nil)
				attachSpendVerification(srv, w.spends, w.watch)
				n.requireOutcome(t, policy.PrivateHomes, w.gate, c, "the API server's reconcile pass")
				want := float64(1)
				if c.genuine {
					want = 0
				}
				status := spendWatchStatus(t, srv)
				for _, key := range []string{"unverifiable_spent_claims", "unverifiable_spent_claims_whatsonchain"} {
					if status[key] != want {
						t.Fatalf("GET /status spend_watch.certgate[%q] = %v, want %v", key, status[key], want)
					}
				}
				if outside := n.calls.spentLookups(); len(outside) != 0 {
					t.Fatalf("a startup check asked the built-in spent-status client: %v", outside)
				}
			})
		}
	}
}

// TestStartupRestoreAdmissionVerifiesEveryClaim covers the reconcile's
// per-member call, RestoreAdmission, on a gate as main wires it, before any
// API server exists. A genuine spend gives ErrRevoked in either mode (the
// review's exp A2 restored it, in lazy mode), and no hostile claim refuses
// or fails the restore (exp A1 refused it, in strict mode): the admission
// is restored, current and pinned.
func TestStartupRestoreAdmissionVerifiesEveryClaim(t *testing.T) {
	for _, mode := range startupModes {
		for _, c := range startupCases() {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				n := newStartupNode(t, mode, c)
				w := n.wire(t)
				outpoint := c.outpoint.String()
				err := w.gate.RestoreAdmission(t.Context(), n.member, outpoint)
				if c.genuine {
					if !errors.Is(err, certgate.ErrRevoked) {
						t.Fatalf("a genuine spend did not refuse the restore with ErrRevoked: %v", err)
					}
					if w.gate.AdmissionMatches(n.member, outpoint) {
						t.Fatal("a revoked admission was restored")
					}
				} else {
					if err != nil {
						t.Fatalf("a hostile claim refused or failed the restore: %v", err)
					}
					if !w.gate.AdmissionMatches(n.member, outpoint) || !w.gate.Admitted(t.Context(), n.member) {
						t.Fatal("the restored admission is not current and pinned")
					}
				}
				if outside := n.calls.spentLookups(); len(outside) != 0 {
					t.Fatalf("the restore asked the built-in spent-status client: %v", outside)
				}
			})
		}
	}
}

// TestSpendVerifierUsesTheContentFetchOnceTheAPIServerExists: until the
// API server exists the verifier fetches through the transaction folder,
// then the providers; from attachSpendVerification on, through the content
// server, resolved at each call. A genuine spender that only the content
// server's P2P source holds cannot be verified before, so the restore is
// kept unchecked, and revokes after.
func TestSpendVerifierUsesTheContentFetchOnceTheAPIServerExists(t *testing.T) {
	c := startupCases()[0]
	if !c.genuine {
		t.Fatal("startupCases()[0] is no longer the genuine spend")
	}
	p2p := hexSource{c.spender: c.raw[c.spender]}
	c.raw = nil // no provider serves the spender
	n := newStartupNode(t, "strict", c)
	w := n.wire(t)
	outpoint := c.outpoint.String()
	if err := w.gate.RestoreAdmission(t.Context(), n.member, outpoint); !errors.Is(err, certgate.ErrRestoredUnchecked) {
		t.Fatalf("before the API server: %v, want the restore kept unchecked", err)
	}
	attachSpendVerification(n.apiServer(w, api.MessagingPolicy{}, p2p), w.spends, w.watch)
	if err := w.gate.RestoreAdmission(t.Context(), n.member, outpoint); !errors.Is(err, certgate.ErrRevoked) {
		t.Fatalf("after attachSpendVerification: %v, want ErrRevoked", err)
	}
	if outside := n.calls.spentLookups(); len(outside) != 0 {
		t.Fatalf("a check asked the built-in spent-status client: %v", outside)
	}
}

// TestMainBuildsTheSpendVerifierBeforeTheFirstReconcile pins main's
// startup order, which the tests above drive: the transaction sources and
// the one spend verifier exist before the certificate gate, which gets
// them when it is built, so both reconcile passes check through them; the
// first pass runs before the mesh starts; and the content fetch is
// attached once the API server exists. Each call is made once, and main
// installs no spend verifier itself.
func TestMainBuildsTheSpendVerifierBeforeTheFirstReconcile(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	at := -1
	for _, call := range []string{
		"buildTxSources(cfg, arcClient, headerStore, logger)",
		"newSpendVerification(proofStore, proofFetcher, headerStore, txFolder, providers)",
		"wireCertificateGate(cfg, verifierWallet, spends, logger)",
		"buildStartupMessagingPolicy(cfg, v3Eng, overlayDir, msgStore, certGate, logger)",
		"startMeshNetworking(context.Background()",
		"api.NewServer(api.ServerConfig{",
		"attachSpendVerification(srv, spends, certWatch)",
	} {
		if count := strings.Count(text, call); count != 1 {
			t.Fatalf("main.go makes %d calls of %s, want 1", count, call)
		}
		i := strings.Index(text, call)
		if i < at {
			t.Fatalf("main.go calls %s out of startup order", call)
		}
		at = i
	}
	if strings.Contains(text, "SetSpendVerifier(") {
		t.Fatal("main.go installs a spend verifier itself, after the gate is built")
	}
}

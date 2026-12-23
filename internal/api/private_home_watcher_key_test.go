package api

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
)

// A private-home claim restored through the real spend watcher: the watcher
// reports member 0's revocation outpoint spent under its own "txid_vout"
// key, the script verifier passes the spend, and the claim is revoked at
// once (the gate's revocation hook, as Server wires it), not at the
// one-hour recheck. Member 1 is untouched.
func TestWatcherReportedSpendRevokesAPrivateHomeClaim(t *testing.T) {
	for _, mode := range reconcileModes {
		t.Run(mode, func(t *testing.T) {
			f := newHomeFixture(t, 2)
			stub := newHomeSpendStub(t)
			spender := f.spend(0) // script-valid, but no provider reports it yet
			gate, watch := newHomeGateWatch(t, mode, time.Millisecond, f.txs, stub, nil)
			if _, err := ReconcilePrivateHomeAdmissions(t.Context(), f.registry, gate); err != nil {
				t.Fatal(err)
			}
			f.requireCurrent(t, true, true)
			revoked := make(chan string, 2)
			gate.OnRevoke("private_homes", func(identity string) {
				if _, _, err := f.registry.RevokeMember(identity); err != nil {
					t.Error(err)
				}
				revoked <- identity
			})
			gate.SetSpendVerifier(certgate.SpendVerifier(f.txs))

			watch.Hint(f.outpoint(0), spender)
			select {
			case identity := <-revoked:
				if identity != f.members[0] {
					t.Fatalf("revoked %s, want member 0", identity)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the watcher's reported spend never revoked the claim")
			}
			f.requireCurrent(t, false, true)
			if gate.AdmissionMatches(f.members[0], f.outpoint(0)) || gate.Admitted(t.Context(), f.members[0]) {
				t.Fatal("member 0 is still admitted after the reported spend")
			}
			if got := gate.AdmissionState(t.Context(), f.members[0]); got != certgate.AdmissionRevoked {
				t.Fatalf("member 0 state %v, want revoked", got)
			}
			if !gate.AdmissionMatches(f.members[1], f.outpoint(1)) {
				t.Fatal("member 1 lost its admission")
			}
		})
	}
}

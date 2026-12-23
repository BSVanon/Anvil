package certgate

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/auth/certificates"
)

// Item 1: the real spend watcher wired to the real gate. A certificate's
// revocation outpoint is "txid.vout" in go-sdk and "txid_vout" in the
// watcher's callback; both name one admission. An admitted certificate
// whose outpoint the watcher reports spent, with the spend verifier
// passing, is refused on the very next request, with no clock advance and
// so long before the one-hour recheck, in both revocation modes.
func TestWatcherReportedSpendRefusesTheNextRequest(t *testing.T) {
	for _, mode := range revocationModes {
		t.Run(mode, func(t *testing.T) {
			stub := newClaimStub(t, "", "") // every provider answers unspent
			clock := &stepClock{now: time.Unix(1_800_000_000, 0)}
			gate, f := newRealGate(t, propertyTransactionSource{}, stub, mode, clock)
			watch := gate.watch.(*spendwatch.Watcher)
			identity := hex.EncodeToString(f.subject.PubKey().Compressed())
			cert := f.certificate(t, f.subject.PubKey(), f.outpoint)
			if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), []*certificates.VerifiableCertificate{cert}); err != nil {
				t.Fatal(err)
			}
			if got := gate.AdmissionState(t.Context(), identity); got != AdmissionCurrent {
				t.Fatalf("admitted: state %v", got)
			}
			revoked := make(chan string, 1)
			gate.OnRevoke("test", func(id string) { revoked <- id })
			gate.SetSpendVerifier(func(_ context.Context, outpoint, _ string) (int, error) {
				if outpoint != canon(f.outpoint.String()) {
					t.Errorf("verifier asked about %q", outpoint)
				}
				return 0, nil
			})
			calls := stub.count()
			watch.Hint(f.outpoint.String(), strings.Repeat("ab", 32)) // dispatched as "txid_vout"
			select {
			case id := <-revoked:
				if id != identity {
					t.Fatalf("revoked %s, want %s", id, identity)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the watcher's reported spend never revoked the admission")
			}
			if got := gate.AdmissionState(t.Context(), identity); got != AdmissionRevoked || gate.Admitted(t.Context(), identity) {
				t.Fatalf("next request: state %v, want revoked", got)
			}
			if err := gate.VerifyAny(t.Context(), f.subject.PubKey(), []*certificates.VerifiableCertificate{cert}); err == nil {
				t.Fatal("a presentation after the reported spend was admitted")
			}
			if stub.count() != calls {
				t.Fatalf("%d provider calls after the reported spend, want none", stub.count()-calls)
			}
		})
	}
}

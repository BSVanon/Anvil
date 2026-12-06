package wallet

import (
	"context"
	"testing"
	"time"
)

// The service view offers the node's runtime abort, keeps the broadcast hook,
// and offers no wallet-wide abandoned-action sweep.
func TestServiceWalletOffersNodeAbortOnly(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	view := nw.ServiceWallet()
	aborter, ok := view.(interface {
		AbortNodeUnsignedActions(context.Context, time.Duration, ...string) (int, error)
	})
	if !ok {
		t.Fatalf("service wallet %T offers no node abort", view)
	}
	if aborted, err := aborter.AbortNodeUnsignedActions(context.Background(), time.Minute, "some label"); err != nil || aborted != 0 {
		t.Fatalf("node abort on a wallet with no unsigned action = %d, error=%v, want 0", aborted, err)
	}
	if _, ok := view.(interface{ RecordBroadcastAcceptance(string) }); !ok {
		t.Fatalf("service wallet %T lost the broadcast hook", view)
	}
	if _, ok := view.(interface{ AbortAbandoned(context.Context) error }); ok {
		t.Fatalf("service wallet %T offers the wallet-wide sweep", view)
	}
}

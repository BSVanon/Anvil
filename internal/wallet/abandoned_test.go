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
	if _, ok := view.(interface {
		AbortNodeUnsignedActions(context.Context, time.Duration, ...string) (int, error)
	}); !ok {
		t.Fatalf("service wallet %T offers no node abort", view)
	}
	if _, ok := view.(interface{ RecordBroadcastAcceptance(string) }); !ok {
		t.Fatalf("service wallet %T lost the broadcast hook", view)
	}
	if _, ok := view.(interface{ AbortAbandoned(context.Context) error }); ok {
		t.Fatalf("service wallet %T offers the wallet-wide sweep", view)
	}
}

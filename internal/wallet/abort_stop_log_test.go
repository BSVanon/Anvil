package wallet

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type refusingAborter struct{}

func (refusingAborter) AbortAction(context.Context, sdk.AbortActionArgs, string) (*sdk.AbortActionResult, error) {
	return nil, errors.New("refused")
}

func twoUnsignedActions(t *testing.T, nw *NodeWallet) (first, second []byte) {
	t.Helper()
	insertedEarning(t, nw, "stop-log-a")
	a, _, _ := unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label}, withdrawOriginator)
	insertedEarning(t, nw, "stop-log-b")
	b, _, _ := unsignedWithdrawalWith(t, nw, []string{withdrawOriginator, nodeaction.Label}, withdrawOriginator)
	return a.SignableTransaction.Reference, b.SignableTransaction.Reference
}

// The startup abort that stops at a row it cannot abort warns with the count
// left and no reference.
func TestStartupAbortWarnsWhenARowCannotBeAborted(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	first, second := twoUnsignedActions(t, nw)
	var out bytes.Buffer
	_, err := abortAllUnsignedWith(context.Background(), nw.provider, refusingAborter{}, slog.New(slog.NewTextHandler(&out, nil)))
	if err == nil {
		t.Fatal("a refused abort returned no error")
	}
	logged := out.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "left=2") {
		t.Fatalf("log = %q, want a warning with left=2", logged)
	}
	if strings.Contains(logged, string(first)) || strings.Contains(logged, string(second)) {
		t.Fatalf("log carries an action reference: %q", logged)
	}
}

// The startup abort that ends at its page limit says so and says more may remain.
func TestStartupAbortWarnsAtThePageLimit(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	twoUnsignedActions(t, nw)
	oldPage, oldPages := nodeActionAbortPage, nodeActionAbortPages
	nodeActionAbortPage, nodeActionAbortPages = 1, 1
	defer func() { nodeActionAbortPage, nodeActionAbortPages = oldPage, oldPages }()
	var out bytes.Buffer
	aborted, err := abortAllUnsignedWith(context.Background(), nw.provider, nw.inner, slog.New(slog.NewTextHandler(&out, nil)))
	if err != nil || aborted != 1 {
		t.Fatalf("aborted=%d error=%v, want 1 and none", aborted, err)
	}
	if logged := out.String(); !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "page limit") {
		t.Fatalf("log = %q, want a page-limit warning", logged)
	}
}

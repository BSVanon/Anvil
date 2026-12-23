package main

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// settleAdvertEntries mines every signed journal entry in dir one block deep
// and lets a poster settle it, so a withdrawal can be published. It returns
// the settled txids.
func settleAdvertEntries(t *testing.T, dir string) []string {
	t.Helper()
	n := advertReceiptNetwork{
		advertPostingNetwork: advertPostingNetwork{channelsCLIChain: channelsCLIChain{height: 1000},
			post: func(context.Context, []byte) (*txrelay.BroadcastResult, error) {
				return &txrelay.BroadcastResult{Accepted: true}, nil
			}},
		proofs: make(map[string][]byte),
	}
	p := nodepost.Open(dir, 2, nodepost.Dependencies{Headers: n, Wallet: n, Proofs: n, Broadcaster: n})
	entries, err := p.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var settled []string
	for _, e := range entries {
		if e.Stage != nodepost.StageSigned {
			continue
		}
		tx, err := transaction.NewTransactionFromBEEF(e.Original.Signed)
		if err != nil {
			t.Fatal(err)
		}
		tx.MerklePath = transaction.NewMerklePath(10, [][]*transaction.PathElement{{{Hash: tx.TxID(), Txid: new(true)}}})
		if n.proofs[e.Original.TxID], err = tx.AtomicBEEF(false); err != nil {
			t.Fatal(err)
		}
		settled = append(settled, e.Original.TxID)
	}
	if err := p.Process(t.Context()); err != nil {
		t.Fatal(err)
	}
	if entries, err = p.Entries(); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Stage == nodepost.StageSigned {
			t.Fatalf("entry %s did not settle", e.Key)
		}
	}
	return settled
}

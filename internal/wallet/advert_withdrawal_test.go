package wallet

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/txrelay"
	oa "github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

type withdrawalCountingWalk struct {
	*noSendNetwork
	posts []string
}

func (n *withdrawalCountingWalk) FetchBEEFQuiet(context.Context, string) ([]byte, string, error) {
	return nil, "", nil
}

func (n *withdrawalCountingWalk) BroadcastBEEFThroughWalk(_ context.Context, raw []byte) (*txrelay.BroadcastResult, error) {
	tx, err := transaction.NewTransactionFromBEEF(raw)
	if err != nil {
		return nil, err
	}
	id := tx.TxID().String()
	n.posts = append(n.posts, id)
	return &txrelay.BroadcastResult{Accepted: true, TxID: id}, nil
}

func TestAdvertWithdrawalRestartKeepsSignedAndReleasesUnsigned(t *testing.T) {
	f := newNoSendLifecycle(t)
	ctx := f.ctx
	pd := pushdrop.PushDrop{Wallet: f.wallet.inner}
	lock, err := pd.Lock(ctx, [][]byte{[]byte("test advert")}, sdk.Protocol{
		SecurityLevel: sdk.SecurityLevelEveryAppAndCounterparty, Protocol: string(overlay.ProtocolSHIP.ID()),
	}, "1", sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatal(err)
	}
	advert := overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: 1, LockingScript: lock},
		&transaction.TransactionOutput{Satoshis: 1, LockingScript: lock})
	advert.MerklePath, err = transaction.NewMerklePathFromCoinbaseTxid(advert.TxID(), 2)
	if err != nil {
		t.Fatal(err)
	}
	f.network.roots[2] = *advert.TxID()
	beef, err := advert.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	adv := federation.NewAdvertiser(f.wallet.inner, "https://node.invalid", nil, nil, nil)
	signed, id, err := adv.BuildRevocation(ctx, []*oa.Advertisement{
		{Protocol: overlay.ProtocolSHIP, OutputIndex: 0, Beef: beef},
		{Protocol: overlay.ProtocolSHIP, OutputIndex: 1, Beef: beef},
	}, nil, func(ref []byte) error {
		f.ref = ref
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(signed.Beef)
	if err != nil || len(tx.Inputs) != 3 {
		t.Fatalf("expected two advert inputs plus wallet funding: %v", err)
	}
	var inputs []string
	for _, input := range tx.Inputs {
		inputs = append(inputs, (transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}).String())
	}
	walk := &withdrawalCountingWalk{noSendNetwork: f.network}
	dir := filepath.Dir(f.path)
	deps := nodepost.Dependencies{Wallet: f.wallet, Headers: walk, Proofs: walk, Broadcaster: walk}
	p := nodepost.Open(dir, 2, deps)
	if got, err := p.Submit(ctx, "withdraw:restart", signed.Beef, string(f.ref), inputs); err != nil || got != id.String() {
		t.Fatalf("keep withdrawal in module: %q %v", got, err)
	}

	unsignedCoin := fundEarningsWallet(t, f.wallet)
	unsigned, _, _ := unsignedWithdrawalWith(t, f.wallet, []string{nodeaction.Label, federation.ManualRevocationLabel}, "anvil")
	unsignedRef := unsigned.SignableTransaction.Reference
	blocked := filepath.Join(dir, "advert-revoke.json")
	if err := os.WriteFile(blocked, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	f.wallet.Close()
	f.open(t)
	f.wallet.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	f.wallet.abortAbandonedActions()
	f.wallet.retryWaitingTransactions(ctx, 0)
	f.requirePosts(t, 0)
	if raw, err := os.ReadFile(blocked); err != nil || string(raw) != "{" {
		t.Fatalf("wallet startup changed the blocked journal: %v", err)
	}

	label := federation.ManualRevocationLabel
	if got := f.wallet.AdvertWithdrawalState(ctx, unsignedRef, nil, label); got != "aborted" {
		t.Fatalf("unsigned action after startup: %q", got)
	}
	if got := f.wallet.AdvertWithdrawalState(ctx, f.ref, &id, label); got != "nosend" {
		t.Fatalf("signed action after startup: %q", got)
	}
	recovered, recoveredID := f.wallet.AdvertWithdrawalSigned(ctx, f.ref, label)
	if recoveredID == nil || *recoveredID != id {
		t.Fatal("restart could not read the signed action by exact reference")
	}
	if got, err := transaction.NewTransactionFromBEEF(recovered); err != nil || !got.TxID().Equal(id) {
		t.Fatalf("recovered BEEF does not contain the original transaction: %v", err)
	}
	for _, wrongRef := range [][]byte{unsignedRef, []byte("unknown")} {
		if raw, id := f.wallet.AdvertWithdrawalSigned(ctx, wrongRef, label); raw != nil || id != nil {
			t.Fatal("returned signed data for a different reference")
		}
	}
	if raw, id := f.wallet.AdvertWithdrawalSigned(ctx, f.ref, "other label"); raw != nil || id != nil {
		t.Fatal("returned signed data for a different label")
	}
	requireEarningsSpendable(t, f.wallet, unsignedCoin)
	deps.Wallet = f.wallet
	p = nodepost.Open(dir, 2, deps)
	if err := p.Process(ctx); err != nil {
		t.Fatal(err)
	}
	if len(walk.posts) != 1 || walk.posts[0] != id.String() {
		t.Fatalf("module walk posted %v", walk.posts)
	}
	f.requirePosts(t, 0)
}

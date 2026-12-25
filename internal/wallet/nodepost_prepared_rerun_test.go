package wallet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
)

type preparedRerun struct {
	f        *noSendLifecycle
	n        *nodePostRegtest
	p        *nodepost.Poster
	dir      string
	lock     *nodepost.DirLock
	offline  *NodeWallet
	original string
	actions  int
}

// spendOnlyInput signs a transaction that spends just the original's fee
// input (the change coin) back to its own locking script.
func spendOnlyInput(t *testing.T, w *NodeWallet, coin *entity.Output, fee int64) *transaction.Transaction {
	t.Helper()
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if coin.SenderIdentityKey != nil {
		stored = *coin.SenderIdentityKey
	}
	sender, err := w.advertChangeSender(t.Context(), stored)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := brc29.Unlock(sender, brc29.KeyID{DerivationPrefix: *coin.DerivationPrefix, DerivationSuffix: *coin.DerivationSuffix}, key)
	if err != nil {
		t.Fatal(err)
	}
	id, err := chainhash.NewHashFromHex(*coin.TxID)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.Inputs = []*transaction.TransactionInput{{SourceTXID: id, SourceTxOutIndex: coin.Vout, SequenceNumber: transaction.DefaultSequenceNumber}}
	tx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: uint64(coin.Satoshis), LockingScript: script.NewFromBytes(coin.LockingScript)})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: uint64(coin.Satoshis - fee), LockingScript: script.NewFromBytes(coin.LockingScript)})
	if tx.Inputs[0].UnlockingScript, err = unlock.Sign(tx, 0); err != nil {
		t.Fatal(err)
	}
	return tx
}

func outgoingActions(t *testing.T, w *NodeWallet) int {
	t.Helper()
	rows, err := w.provider.TransactionEntity().Read().IsOutgoing().Equals(true).Find(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// newPreparedRerun stops a three-input recovery after the eligibility check
// and the prepared marker, before any release. Then a transaction spending
// only input three is mined and reaches six confirmations, so the spend
// report names it.
func newPreparedRerun(t *testing.T) *preparedRerun {
	t.Helper()
	r := &preparedRerun{f: newNoSendLifecycle(t)}
	r.n = &nodePostRegtest{noSendNetwork: r.f.network}
	buildMultiInputNodePost(t, r.f, r.n, func(string) { r.f.network.mine(t, r.f.raw.TxID()) })
	fee := r.f.changes(t, r.f.funding)[0]
	if got := r.f.raw.Inputs[2]; got.SourceTXID.String() != *fee.TxID || got.SourceTxOutIndex != fee.Vout {
		t.Fatalf("input three is not the fee coin: %s.%d", got.SourceTXID, got.SourceTxOutIndex)
	}
	r.dir = t.TempDir()
	r.p = regtestPoster(r.dir, r.f, r.n, r.f.wallet)
	r.original = submitRegtestAdvert(t, r.p, r.f)
	r.n.tip += 2
	competitor := spendOnlyInput(t, r.f.wallet, fee, 200)
	lock, err := nodepost.LockDataDir(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	r.lock = lock
	r.f.wallet.Close()
	r.offline, err = openAdvertRecovery(testWIF, filepath.Dir(r.f.path), r.f.network, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.offline.Close)
	prepare := r.offline.PrepareAdvertReplacement(testWIF)
	_, err = r.p.ReplaceOffline(t.Context(), r.lock, nodePostTopic, func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		if _, err := prepare(ctx, c, previous, resuming); err != nil {
			return nil, err
		}
		return func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
			return nodepost.Candidate{}, errors.New("fixture stops before release")
		}, nil
	})
	if !errors.Is(err, nodepost.ErrOffline) || !nodepost.RecoveryInterrupted(r.dir) {
		t.Fatalf("prepared interruption: %v", err)
	}
	if err := r.n.broadcast(competitor.Bytes()); err != nil {
		t.Fatal(err)
	}
	r.f.network.mine(t, competitor.TxID())
	r.n.tip += 5
	r.n.spender = competitor.TxID().String()
	requireNodePostInputClaims(t, r.offline, r.f.raw, r.original, true)
	r.actions = outgoingActions(t, r.offline)
	return r
}

// The prepared rerun re-checks eligibility first and refuses the release a new
// build needs; the wallet's own read-back then confirms the original's claims
// before the marker goes. The wallet signs and claims nothing new.
func TestPreparedRerunDoesNotSignAfterInputSpent(t *testing.T) {
	r := newPreparedRerun(t)
	id, err := r.p.ReplaceOffline(t.Context(), r.lock, nodePostTopic, r.offline.PrepareAdvertReplacement(testWIF))
	if id != "" || !errors.Is(err, nodepost.ErrClaimRestored) || nodepost.RecoveryInterrupted(r.dir) {
		t.Fatalf("ineligible prepared rerun: id=%q err=%v", id, err)
	}
	requireNodePostInputClaims(t, r.offline, r.f.raw, r.original, true)
	if got := outgoingActions(t, r.offline); got != r.actions {
		t.Fatalf("the wallet created %d new actions", got-r.actions)
	}
}

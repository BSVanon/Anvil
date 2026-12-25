package wallet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func nodePostFixtureFunding(tx *transaction.Transaction) []string {
	coins := make([]string, 0, len(tx.Inputs))
	for _, in := range tx.Inputs {
		coins = append(coins, (transaction.Outpoint{Txid: *in.SourceTXID, Index: in.SourceTxOutIndex}).String())
	}
	return coins
}

func buildMultiInputNodePost(t *testing.T, f *noSendLifecycle, n *nodePostRegtest, mine func(string)) {
	t.Helper()
	baskets, err := f.wallet.provider.OutputBasketsEntity().Read().Name().Equals(wdk.BasketNameForChange).Find(f.ctx)
	if err != nil || len(baskets) != 1 {
		t.Fatalf("read fixture change basket: %d, %v", len(baskets), err)
	}
	if err := f.wallet.provider.OutputBasketsEntity().Update(f.ctx, &entity.OutputBasketUpdateSpecification{
		UserID: baskets[0].UserID, Name: &baskets[0].Name, NumberOfDesiredUTXOs: new(int64(1)),
		MinimumDesiredUTXOValue: &baskets[0].MinimumDesiredUTXOValue,
	}); err != nil {
		t.Fatal(err)
	}
	pd := pushdrop.PushDrop{Wallet: f.wallet.inner}
	protocols := []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP}
	mint := sdk.CreateActionArgs{Description: "Mint two fixture adverts",
		Options: &sdk.CreateActionOptions{NoSend: new(true), SignAndProcess: new(false), RandomizeOutputs: new(false)}}
	for _, protocol := range protocols {
		lock, err := pd.Lock(t.Context(), [][]byte{[]byte(protocol), []byte("fixture")},
			nodePostFixtureProtocol(protocol), "1", sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
		if err != nil {
			t.Fatal(err)
		}
		mint.Outputs = append(mint.Outputs, sdk.CreateActionOutput{LockingScript: *lock, Satoshis: 1, OutputDescription: "Fixture advert"})
	}
	result, err := f.wallet.inner.CreateAction(f.ctx, mint, "anvil")
	if err != nil || result == nil || result.SignableTransaction == nil {
		t.Fatalf("create mint: %v", err)
	}
	f.signMultiInputFixture(t, result.SignableTransaction, nil)
	p := regtestPoster(t.TempDir(), f, n, f.wallet)
	id := submitRegtestAdvert(t, p, f)
	if err := n.broadcast(f.raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	mine(id)
	processRegtestAdvert(t, p)
	if count := len(f.changes(t, id)); p.Pending(nodePostTopic) || count != 1 {
		t.Fatalf("fixture mint did not settle with one change coin: count=%d, doctor=%+v", count, p.Doctor(n.tip))
	}
	f.funding = id
	coin := f.changes(t, id)[0]
	parent, err := f.wallet.provider.GetBeefForTransaction(f.ctx, id, wdk.StorageGetBeefOptions{})
	if err != nil {
		t.Fatal(err)
	}
	beef, err := parent.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	args := sdk.CreateActionArgs{Description: "Withdraw two fixture adverts", InputBEEF: beef, Options: mint.Options}
	type signer func(*transaction.Transaction, uint32) (*script.Script, error)
	signers := make(map[uint32]signer)
	for i, protocol := range protocols {
		unlocker := pd.Unlock(t.Context(), nodePostFixtureProtocol(protocol), "1", sdk.Counterparty{Type: sdk.CounterpartyTypeAnyone}, sdk.SignOutputsAll, false)
		vout := uint32(i)
		args.Inputs = append(args.Inputs, sdk.CreateActionInput{Outpoint: transaction.Outpoint{Txid: *f.raw.TxID(), Index: vout},
			InputDescription: "Withdraw fixture advert", UnlockingScriptLength: unlocker.EstimateLength()})
		signers[vout] = func(tx *transaction.Transaction, vin uint32) (*script.Script, error) {
			return unlocker.Sign(tx, int(vin))
		}
	}
	key, err := ec.PrivateKeyFromWif(testWIF)
	if err != nil {
		t.Fatal(err)
	}
	var senderKey string
	if coin.SenderIdentityKey != nil {
		senderKey = *coin.SenderIdentityKey
	}
	sender, err := f.wallet.advertChangeSender(f.ctx, senderKey)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := brc29.Unlock(sender, brc29.KeyID{DerivationPrefix: *coin.DerivationPrefix, DerivationSuffix: *coin.DerivationSuffix}, key)
	if err != nil {
		t.Fatal(err)
	}
	args.Inputs = append(args.Inputs, sdk.CreateActionInput{Outpoint: transaction.Outpoint{Txid: *f.raw.TxID(), Index: coin.Vout},
		InputDescription: "Pay withdrawal fee", UnlockingScriptLength: 108})
	signers[coin.Vout] = unlock.Sign
	result, err = f.wallet.inner.CreateAction(f.ctx, args, "anvil")
	if err != nil || result == nil || result.SignableTransaction == nil {
		t.Fatalf("create three-input withdrawal: %v", err)
	}
	tx, err := transaction.NewTransactionFromBEEF(result.SignableTransaction.Tx)
	if err != nil || len(tx.Inputs) != 3 {
		t.Fatalf("signable withdrawal input count: %v", err)
	}
	for i, in := range tx.Inputs {
		in.SequenceNumber = ^uint32(0) - uint32(i)
	}
	spends := make(map[uint32]sdk.SignActionSpend, 3)
	for i, in := range tx.Inputs {
		unlocking, err := signers[in.SourceTxOutIndex](tx, uint32(i))
		if err != nil {
			t.Fatal(err)
		}
		spends[uint32(i)] = sdk.SignActionSpend{UnlockingScript: *unlocking, SequenceNumber: &in.SequenceNumber}
	}
	f.signMultiInputFixture(t, result.SignableTransaction, spends)
}

func nodePostFixtureProtocol(protocol overlay.Protocol) sdk.Protocol {
	return sdk.Protocol{SecurityLevel: sdk.SecurityLevelEveryAppAndCounterparty, Protocol: string(protocol.ID())}
}

func (f *noSendLifecycle) signMultiInputFixture(t *testing.T, signable *sdk.SignableTransaction, spends map[uint32]sdk.SignActionSpend) {
	t.Helper()
	f.ref = signable.Reference
	var err error
	f.signed, err = f.wallet.inner.SignAction(f.ctx, sdk.SignActionArgs{
		Reference: f.ref, Spends: spends, Options: &sdk.SignActionOptions{NoSend: new(true)},
	}, "anvil")
	if err != nil || f.signed == nil {
		t.Fatalf("sign fixture action: %v", err)
	}
	f.raw, err = transaction.NewTransactionFromBEEF(f.signed.Tx)
	if err != nil {
		t.Fatal(err)
	}
}

func requireNodePostInputClaims(t *testing.T, wallet *NodeWallet, original *transaction.Transaction, candidate string, exactOwner bool) {
	t.Helper()
	actions, err := wallet.provider.TransactionEntity().Read().TxID().Equals(candidate).Find(t.Context())
	if err != nil || len(actions) != 1 {
		t.Fatalf("find claim owner: %d rows, %v", len(actions), err)
	}
	for _, coin := range nodePostFixtureFunding(original) {
		row, err := wallet.advertCoin(t.Context(), actions[0].UserID, coin)
		if err != nil || row.Spendable || row.SpentBy == nil || (exactOwner && *row.SpentBy != actions[0].ID) {
			t.Fatalf("input %s has an incorrect claim for candidate %s: %+v, %v", coin, candidate, row, err)
		}
		index, err := wallet.advertFundingIndex(t.Context(), row.ID)
		if err != nil || len(index) != 0 {
			t.Fatalf("input %s is fundable: %+v, %v", coin, index, err)
		}
	}
}

func TestMultiInputOfflineRecoveryStages(t *testing.T) {
	for _, stage := range []string{"prepared", "released", "signed-before-commit", "signed-after-commit", "legacy-signed", "restore-original-claims"} {
		t.Run(stage, func(t *testing.T) {
			f := newNoSendLifecycle(t)
			n := &nodePostRegtest{noSendNetwork: f.network}
			buildMultiInputNodePost(t, f, n, func(string) { f.network.mine(t, f.raw.TxID()) })
			dir := t.TempDir()
			p := regtestPoster(dir, f, n, f.wallet)
			original := submitRegtestAdvert(t, p, f)
			n.tip += 2
			lock, err := nodepost.LockDataDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			f.wallet.Close()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			open := func() *NodeWallet {
				t.Helper()
				offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, logger)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(offline.Close)
				return offline
			}
			offline := open()
			prepare := offline.PrepareAdvertReplacement(testWIF)
			stop := errors.New("fixture interruption")
			var saved string
			var interrupted bool
			_, err = p.ReplaceOffline(t.Context(), lock, nodePostTopic, func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
				run, err := prepare(ctx, c, previous, resuming)
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					if stage == "prepared" {
						interrupted = true
						return nodepost.Candidate{}, stop
					}
					replacement, err := run(ctx, func(c *nodepost.Candidate) error {
						if c != nil && stage == "legacy-signed" {
							return nil
						}
						if err := checkpoint(c); err != nil {
							return err
						}
						requireNodePostInputClaims(t, offline, f.raw, original, true)
						if c == nil && (stage == "released" || stage == "restore-original-claims") ||
							c != nil && stage == "signed-before-commit" {
							interrupted = true
							return stop
						}
						return nil
					})
					if err != nil {
						return replacement, err
					}
					interrupted, saved = true, replacement.TxID
					return replacement, stop
				}, nil
			})
			wantErr := nodepost.ErrOffline
			if stage == "released" || stage == "restore-original-claims" || stage == "legacy-signed" {
				wantErr = nodepost.ErrCoinFreed
			}
			if !interrupted || !errors.Is(err, wantErr) || !nodepost.RecoveryInterrupted(dir) {
				t.Fatalf("interruption at %s did not leave the expected guard: %v", stage, err)
			}
			offline.Close()
			offline = open()
			owner := original
			if saved != "" {
				owner = saved
			}
			requireNodePostInputClaims(t, offline, f.raw, owner, true)
			p = regtestPoster(dir, f, n, offline)
			wif := testWIF
			if stage == "restore-original-claims" {
				wif = ""
			}
			n.strictChecked = nil
			id, err := p.ReplaceOffline(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(wif))
			// No replacement committed at these stages: the rerun asks about
			// every input again before the wallet may build.
			if uncommitted := stage != "signed-after-commit" && stage != "legacy-signed"; uncommitted &&
				!slices.Equal(n.strictChecked, nodePostFixtureFunding(f.raw)) {
				t.Fatalf("rerun at %s skipped the eligibility check: %v", stage, n.strictChecked)
			}
			if stage == "restore-original-claims" {
				if !errors.Is(err, nodepost.ErrClaimRestored) || nodepost.RecoveryInterrupted(dir) {
					t.Fatalf("restore claims: %v", err)
				}
				id = original
			} else if err != nil || id == "" || id == original || (saved != "" && id != saved) || nodepost.RecoveryInterrupted(dir) {
				t.Fatalf("resume: id=%s saved=%s err=%v", id, saved, err)
			}
			requireNodePostInputClaims(t, offline, f.raw, id, true)
		})
	}
}

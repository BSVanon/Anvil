package wallet

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	anvilstorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

func unminedDepositFixture(t *testing.T, nw *NodeWallet) (sdk.InternalizeActionArgs, string) {
	t.Helper()
	return unminedDepositFixtureWithSecondOutput(t, nw, false)
}

func unminedDepositFixtureWithSecondOutput(t *testing.T, nw *NodeWallet, secondOutput bool) (sdk.InternalizeActionArgs, string) {
	t.Helper()
	recipient, err := nw.inner.GetPublicKey(t.Context(), sdk.GetPublicKeyArgs{IdentityKey: true}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	sender, public := sdk.AnyoneKey()
	prefix, suffix := []byte("deposit-prefix"), []byte("deposit-suffix")
	lock, err := brc29.LockForCounterparty(sender, brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}, recipient.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	address, err := script.NewAddressFromPublicKey(public, true)
	if err != nil {
		t.Fatal(err)
	}
	parentLock, err := p2pkh.Lock(address)
	if err != nil {
		t.Fatal(err)
	}
	parent := transaction.NewTransaction()
	parentSats := uint64(100_001)
	if secondOutput {
		parentSats += 40_000
	}
	parent.AddOutput(&transaction.TransactionOutput{Satoshis: parentSats, LockingScript: parentLock})
	anchor := scannerFixtureForTx(t, nw, parent)
	_, provedParent, _, err := transaction.ParseBeef(anchor.beef)
	if err != nil || provedParent == nil || provedParent.MerklePath == nil {
		t.Fatalf("read anchored parent: %v", err)
	}

	payment := transaction.NewTransaction()
	unlock, err := p2pkh.Unlock(sender, nil)
	if err != nil {
		t.Fatal(err)
	}
	payment.AddInputFromTx(provedParent, 0, unlock)
	payment.AddOutput(&transaction.TransactionOutput{Satoshis: 100_000, LockingScript: lock})
	if secondOutput {
		payment.AddOutput(&transaction.TransactionOutput{Satoshis: 40_000, LockingScript: lock})
	}
	if err := payment.Sign(); err != nil {
		t.Fatal(err)
	}
	beef, err := payment.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return sdk.InternalizeActionArgs{
		Tx: beef, Description: "test wallet deposit", Labels: []string{"test-deposit"},
		Outputs: []sdk.InternalizeOutput{{
			Protocol: sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: public,
			},
		}},
	}, payment.TxID().String()
}

func TestDepositPinnedToolboxReplay(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	for attempt := 1; attempt <= 2; attempt++ {
		result, err := nw.inner.InternalizeAction(t.Context(), args, "anvil")
		if err != nil || result == nil || !result.Accepted {
			t.Fatalf("attempt %d: result=%+v error=%v", attempt, result, err)
		}
		outputs, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(t.Context())
		if err != nil || len(outputs) != 1 || outputs[0].Satoshis != 100_000 {
			t.Fatalf("attempt %d: outputs=%+v error=%v", attempt, outputs, err)
		}
		balance, err := BasketSatoshis(t.Context(), nw.Wallet(), "default", "anvil")
		if err != nil || balance != 100_000 {
			t.Fatalf("attempt %d: default balance=%d error=%v", attempt, balance, err)
		}
		t.Logf("attempt %d: accepted=%t, %d output of %d satoshis, status=%s", attempt, result.Accepted, len(outputs), outputs[0].Satoshis, outputs[0].TxStatus)
	}
}

func TestDepositPinnedToolboxSpendsUnminedAdvert(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	args, txid := unminedDepositFixture(t, nw)
	walk := &acceptingDepositWalk{t: t}
	result, err := nw.Deposit(t.Context(), args, walk)
	if err != nil || result == nil || result.DefaultBalance != 100_000 {
		t.Fatalf("deposit unmined payment: result=%+v error=%v", result, err)
	}
	advertiser := anvilstorage.NewAdvertiser(nw.Wallet(), "https://storage.example", nil)
	advert, _, err := advertiser.Mint(t.Context(), anvilstorage.Object{
		ID: "test-object", Hash: strings.Repeat("ab", 32), Size: 10, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, tx, _, err := transaction.ParseBeef(advert.BEEF)
	if err != nil || tx == nil || len(tx.Inputs) != 1 || tx.Inputs[0].SourceTXID.String() != txid {
		t.Fatalf("advert did not spend the unmined payment: %v", err)
	}
	t.Logf("advert spent the unmined payment: %s", advert.Outpoint)

	nw.Close()
	nw = reopen()
	replayed, err := nw.Deposit(t.Context(), args, walk)
	if err != nil || replayed == nil || replayed.Satoshis != result.Satoshis || replayed.TxID != result.TxID ||
		replayed.DefaultBalance >= result.DefaultBalance || walk.calls != 1 {
		t.Fatalf("replay after spend and restart: result=%+v error=%v walks=%d", replayed, err, walk.calls)
	}
}

type acceptingDepositWalk struct {
	t      *testing.T
	calls  int
	onPost func()
}

func (w *acceptingDepositWalk) BroadcastToARCTxContextWithOptions(_ context.Context, tx *transaction.Transaction, options txrelay.SubmitOptions) (*txrelay.BroadcastResult, error) {
	w.calls++
	if tx.Inputs[0].SourceTransaction == nil || !options.ResolveDuplicates {
		w.t.Error("walk did not receive the validated parent or resolve duplicates")
	}
	if w.onPost != nil {
		w.onPost()
	}
	return &txrelay.BroadcastResult{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK", Accepted: true, AlreadyKnown: true}, nil
}

package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// capWallet is a wallet whose advert listing returns one spendable advert of
// the object, and which, when first listed, finds the object already holding
// a full set of kept revocation references. Any action it is asked to create
// is counted.
type capWallet struct {
	wallet.Interface
	s       *Store
	adv     *Advertiser
	obj     Object
	filled  atomic.Bool
	creates atomic.Int64
}

func (w *capWallet) ListOutputs(ctx context.Context, _ wallet.ListOutputsArgs, _ string) (*wallet.ListOutputsResult, error) {
	if w.filled.CompareAndSwap(false, true) {
		for i := 0; i < maxTakedownOpenActions; i++ {
			if err := w.s.keepTakedownOpenAction(w.obj.ID, fmt.Sprintf("held:%d", i), "ref"); err != nil {
				return nil, err
			}
		}
	}
	lock, err := w.adv.lock(ctx, w.obj, w.obj.Expiry)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes(lock)})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	raw, err := beef.Bytes()
	if err != nil {
		return nil, err
	}
	return &wallet.ListOutputsResult{
		BEEF: raw,
		Outputs: []wallet.Output{{
			Satoshis: 1, Spendable: true, Outpoint: transaction.Outpoint{Txid: *tx.TxID(), Index: 0},
			Tags: []string{"object_identifier_" + hex.EncodeToString([]byte(w.obj.ID))},
		}},
	}, nil
}

func (w *capWallet) ListActions(context.Context, wallet.ListActionsArgs, string) (*wallet.ListActionsResult, error) {
	return &wallet.ListActionsResult{}, nil
}

func (w *capWallet) CreateAction(context.Context, wallet.CreateActionArgs, string) (*wallet.CreateActionResult, error) {
	w.creates.Add(1)
	return nil, errors.New("the wallet must not be asked to create an action")
}

// A takedown that finds another advert output while the object already holds
// a full set of kept references refuses inside finishTakedown, before it
// submits or asks the wallet to create an action (which could not be kept).
func TestFinishTakedownRefusesAtOpenCapBeforeSubmitOrCreate(t *testing.T) {
	s, _ := newTestStore(t, nil)
	obj := putBytes(t, s, []byte("finish cap object"), "")
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	base, err := wallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	var submits atomic.Int64
	adv := NewAdvertiser(nil, "https://storage.invalid", func(context.Context, overlay.TaggedBEEF) error {
		submits.Add(1)
		return nil
	})
	w := &capWallet{Interface: base, s: s, adv: adv, obj: obj}
	adv.wallet = w
	err = s.TakedownObject(context.Background(), adv, obj.ID)
	if !errors.Is(err, errTooManyOpenActions) {
		t.Fatalf("takedown at the cap = %v, want the cap refusal", err)
	}
	if got := w.creates.Load(); got != 0 {
		t.Fatalf("the wallet was asked to create %d actions at the cap, want none", got)
	}
	if got := submits.Load(); got != 0 {
		t.Fatalf("%d adverts were submitted at the cap, want none", got)
	}
}

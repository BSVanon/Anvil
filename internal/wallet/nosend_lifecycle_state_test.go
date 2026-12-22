package wallet

import (
	"fmt"
	"testing"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func (f *noSendLifecycle) requireInput(t *testing.T, input *entity.Output, free bool) {
	t.Helper()
	if input.Spendable != free || (input.SpentBy == nil) != free {
		t.Fatalf("funding output spendable=%t linked=%t, want free=%t", input.Spendable, input.SpentBy != nil, free)
	}
	inputUTXOs, err := f.wallet.provider.UserUTXOEntity().Read().OutputID().Equals(input.ID).Find(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if free && (len(inputUTXOs) != 1 || inputUTXOs[0].ReservedByID != nil) || !free && len(inputUTXOs) != 0 {
		t.Fatalf("unexpected funding UTXOs after signing: %+v", inputUTXOs)
	}
}

func (f *noSendLifecycle) requireActionChange(t *testing.T, want noSendState) map[string]uint64 {
	t.Helper()
	txid := f.signed.Txid.String()
	change := f.changes(t, txid)
	status := f.storedAction(t).Status
	known := f.known(t, txid)
	t.Logf("action=%s known=%s attempted=%d posted=%t changeRows=%d", status, known.Status, known.Attempts, known.WasBroadcast, len(change))
	if status != want.action || known.Status != want.request {
		t.Fatalf("state differs from %+v", want)
	}
	if len(change) != len(f.raw.Outputs)-1 {
		t.Fatalf("change row count=%d, expected %d", len(change), len(f.raw.Outputs)-1)
	}
	wantListed := make(map[string]uint64)
	seen := make(map[uint32]bool)
	for _, row := range change {
		if seen[row.Vout] || row.BasketName == nil || *row.BasketName != wdk.BasketNameForChange {
			t.Fatalf("duplicate change outpoint or incorrect basket: %+v", row)
		}
		seen[row.Vout] = true
		utxos, err := f.wallet.provider.UserUTXOEntity().Read().OutputID().Equals(row.ID).Find(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var tier wdk.UTXOStatus
		if len(utxos) > 1 {
			t.Fatalf("duplicated change UTXOs: %+v", utxos)
		}
		if len(utxos) == 1 {
			tier = utxos[0].Status
		}
		if tier != want.changeUTXO || row.Spendable != (want.balance == "change" || want.failedChange) {
			t.Fatalf("change %d: spendable flag=%t UTXO tier=%s, wanted tier=%s", row.Vout, row.Spendable, tier, want.changeUTXO)
		}
		if want.balance == "change" {
			wantListed[fmt.Sprintf("%s.%d", txid, row.Vout)] = f.raw.Outputs[row.Vout].Satoshis
		}
	}
	return wantListed
}

func (f *noSendLifecycle) requireListed(t *testing.T, wantListed map[string]uint64) {
	t.Helper()
	balance, err := f.wallet.inner.Balance(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	limit := uint32(100)
	outputs, err := f.wallet.inner.ListOutputs(f.ctx, sdk.ListOutputsArgs{Basket: wdk.BasketNameForChange, Limit: &limit}, "anvil")
	if err != nil {
		t.Fatal(err)
	}
	var wantBalance uint64
	for _, satoshis := range wantListed {
		wantBalance += satoshis
	}
	t.Logf("listed=%d balance=%d", len(outputs.Outputs), balance)
	if balance != wantBalance || len(outputs.Outputs) != len(wantListed) {
		t.Fatalf("balance=%d want=%d, listed=%d want=%d", balance, wantBalance, len(outputs.Outputs), len(wantListed))
	}
	for _, row := range outputs.Outputs {
		outpoint := row.Outpoint.String()
		if _, ok := wantListed[outpoint]; !ok {
			t.Fatalf("unexpected listed output %s", outpoint)
		}
		delete(wantListed, outpoint)
	}
}

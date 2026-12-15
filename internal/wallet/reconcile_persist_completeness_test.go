package wallet

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

type generationMutationFixture struct {
	nw           *NodeWallet
	source       *providerGenerationSource
	txid         string
	inputKey     string
	output       *entity.Output
	spare        *entity.Output
	userID       int
	knownTbl     string
	utxoTbl      string
	txTbl        string
	substituteID uint
}

func newGenerationMutationFixture(t *testing.T) *generationMutationFixture {
	t.Helper()
	nw, _ := newStorageBroadcastWallet(t)
	txid := fundStorageWallet(t, nw)
	outputs, err := nw.provider.OutputsEntity().Read().TxID().Equals(txid).Find(context.Background())
	if err != nil || len(outputs) != 1 {
		t.Fatalf("find generated output: count=%d error=%v", len(outputs), err)
	}
	known := knownRow(t, nw, txid)
	parsed, err := transaction.NewTransactionFromBytes(known.RawTx)
	if err != nil || len(parsed.Inputs) == 0 {
		t.Fatalf("parse generated known transaction: inputs=%d error=%v", len(parsed.Inputs), err)
	}
	basket := wdk.BasketNameForChange
	spare := &entity.Output{
		UserID: outputs[0].UserID, TransactionID: outputs[0].TransactionID,
		Satoshis: 7, TxID: &txid, TxStatus: wdk.TxStatusCompleted, Vout: 99,
		LockingScript: []byte{0x51}, BasketName: &basket, Spendable: true,
		Description: "unindexed generation output", ProvidedBy: string(wdk.ProvidedByStorage),
	}
	if err := nw.provider.OutputsEntity().Create(context.Background(), spare); err != nil {
		t.Fatal(err)
	}
	substituteID := seedTerminalGenerationRow(t, nw, "old-substitution")
	return &generationMutationFixture{
		nw: nw, txid: txid, inputKey: reconcileOutpoint(parsed.Inputs[0]), output: outputs[0], spare: spare,
		userID: outputs[0].UserID, knownTbl: knownTxTable(t, nw), utxoTbl: userUTXOTable(t, nw), txTbl: walletTxTable(t, nw), substituteID: substituteID,
		source: &providerGenerationSource{provider: nw.provider, identityKey: nw.reconcile.identityKey, headers: nw.services.headerStore},
	}
}

func walletTxTable(t *testing.T, nw *NodeWallet) string {
	t.Helper()
	tables, err := nw.provider.Database.DB.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		name := strings.ToLower(table)
		if strings.Contains(name, "transaction") && !strings.Contains(name, "known") {
			return table
		}
	}
	t.Fatalf("wallet transaction table not found in %v", tables)
	return ""
}

func userUTXOTable(t *testing.T, nw *NodeWallet) string {
	t.Helper()
	tables, err := nw.provider.Database.DB.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		name := strings.ToLower(table)
		if strings.Contains(name, "user") && strings.Contains(name, "utxo") {
			return table
		}
	}
	t.Fatalf("UserUTXO table not found in %v", tables)
	return ""
}

func knownTxTable(t *testing.T, nw *NodeWallet) string {
	t.Helper()
	tables, err := nw.provider.Database.DB.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if strings.Contains(table, "known") && strings.Contains(table, "tx") {
			return table
		}
	}
	t.Fatalf("known transaction table not found in %v", tables)
	return ""
}

func assertMutationInvalidatesMarker(t *testing.T, mutate func(*generationMutationFixture)) {
	t.Helper()
	fixture := newGenerationMutationFixture(t)
	before, err := fixture.source.generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/settled.json"
	if err := writeSettledState(path, reconcileSettledState{
		Version: reconcileSettledVersion, Policy: "completeness", Generation: before,
		Snapshot: ReconcileSnapshot{Enabled: true, Settled: true},
	}); err != nil {
		t.Fatal(err)
	}
	mutate(fixture)
	after, err := fixture.source.generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sameGeneration(before, after) {
		t.Fatal("mutation left the generated state unchanged")
	}
	r := newReconciler(fixture.nw.reconcileStore(), fixture.nw.services, newFakeSpends(), ReconcileConfig{}, fixture.nw.reconcile.lines, fixture.nw.logger)
	r.configurePersistence(context.Background(), &reconcilePersistence{
		path: path, policy: "completeness", source: fixture.source, restarting: true,
	})
	if snap := r.Snapshot(); snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
		t.Fatalf("mismatched marker did not force a re-walk: %+v", snap)
	}
}

func TestEveryGeneratedStateMutationClassInvalidatesTheMarker(t *testing.T) {
	knownMutation := func(values map[string]any) func(*generationMutationFixture) {
		return func(f *generationMutationFixture) {
			if err := f.nw.provider.Database.DB.Table(f.knownTbl).Where("tx_id = ?", f.txid).Updates(values).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name   string
		mutate func(*generationMutationFixture)
	}{
		{name: "known transaction status", mutate: knownMutation(map[string]any{"status": string(wdk.ProvenTxStatusCompleted)})},
		{name: "known transaction raw tx", mutate: func(f *generationMutationFixture) {
			row := knownRow(t, f.nw, f.txid)
			tx, err := transaction.NewTransactionFromBytes(row.RawTx)
			if err != nil {
				t.Fatal(err)
			}
			tx.Version++
			knownMutation(map[string]any{"raw_tx": tx.Bytes()})(f)
		}},
		{name: "known transaction BEEF", mutate: knownMutation(map[string]any{"input_beef": []byte{0x01, 0x02}})},
		{name: "known transaction proof fields", mutate: knownMutation(map[string]any{
			"merkle_path": []byte{0x03}, "merkle_root": fmt.Sprintf("%064x", 3),
		})},
		{name: "known transaction block identity", mutate: knownMutation(map[string]any{
			"block_height": uint32(7), "block_hash": fmt.Sprintf("%064x", 7),
		})},
		{name: "output row", mutate: func(f *generationMutationFixture) {
			description := "changed generated output"
			if err := f.nw.provider.OutputsEntity().Update(context.Background(), &entity.OutputUpdateSpecification{ID: f.output.ID, Description: &description}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "UserUTXO added", mutate: func(f *generationMutationFixture) {
			if err := f.nw.provider.UserUTXOEntity().Create(context.Background(), &entity.UserUTXO{
				UserID: f.userID, OutputID: f.spare.ID, BasketName: wdk.BasketNameForChange,
				Satoshis: 7, EstimatedInputSize: 1, Status: wdk.UTXOStatusMined,
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "UserUTXO removed", mutate: func(f *generationMutationFixture) {
			if err := f.nw.provider.Database.DB.Exec("DELETE FROM "+f.utxoTbl+" WHERE output_id = ?", f.output.ID).Error; err != nil {
				t.Fatal(err)
			}
		}},
		{name: "UserUTXO changed", mutate: func(f *generationMutationFixture) {
			satoshis := uint64(f.output.Satoshis + 1)
			if err := f.nw.provider.UserUTXOEntity().Update(context.Background(), &entity.UserUTXOUpdateSpecification{OutputID: f.output.ID, Satoshis: &satoshis}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "dead record auxiliary key", mutate: setGeneratedKey(t, func(f *generationMutationFixture) string { return reconcileDeadPrefix + f.txid })},
		{name: "sweep auxiliary key", mutate: setGeneratedKey(t, func(f *generationMutationFixture) string { return reconcileSweepPrefix + f.inputKey })},
		{name: "stranded auxiliary key", mutate: setGeneratedKey(t, func(f *generationMutationFixture) string { return reconcileStrandedPrefix + f.inputKey })},
		{name: "stranded count auxiliary key", mutate: setGeneratedKey(t, func(*generationMutationFixture) string { return reconcileStrandedCount })},
		{name: "pending cursor auxiliary key", mutate: setGeneratedKey(t, func(*generationMutationFixture) string { return reconcileCursorKey })},
		{name: "backfill cursor auxiliary key", mutate: setGeneratedKey(t, func(*generationMutationFixture) string { return reconcileFillCursorKey })},
		{name: "reorg cursor auxiliary key", mutate: setGeneratedKey(t, func(*generationMutationFixture) string { return reconcileReorgCursorKey })},
		{name: "checkpoint auxiliary key", mutate: func(f *generationMutationFixture) {
			if err := writeReorgCheck(context.Background(), f.nw.reconcileStore(), reorgCheck{Height: f.nw.services.headerStore.Tip(), Hash: "checkpoint"}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "count-preserving transaction substitution", mutate: func(f *generationMutationFixture) {
			if err := f.nw.provider.Database.DB.Exec("DELETE FROM "+f.txTbl+" WHERE id = ?", f.substituteID).Error; err != nil {
				t.Fatal(err)
			}
			seedTerminalGenerationRow(t, f.nw, "new-substitution-row")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assertMutationInvalidatesMarker(t, tc.mutate) })
	}
}

func setGeneratedKey(t *testing.T, key func(*generationMutationFixture) string) func(*generationMutationFixture) {
	return func(f *generationMutationFixture) {
		if err := f.nw.provider.SetKeyValue(context.Background(), key(f), []byte("changed")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckpointHeaderReorgInvalidatesTheMarker(t *testing.T) {
	w := newReorgWallet(t, true)
	hash := localHashAt(t, w.nw.services, w.gHeight)
	if err := writeReorgCheck(context.Background(), w.nw.reconcileStore(), reorgCheck{Height: w.gHeight, Hash: hash}); err != nil {
		t.Fatal(err)
	}
	source := &providerGenerationSource{provider: w.nw.provider, identityKey: w.nw.reconcile.identityKey, headers: w.nw.services.headerStore}
	before, err := source.generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/settled.json"
	if err := writeSettledState(path, reconcileSettledState{
		Version: reconcileSettledVersion, Policy: "reorg-anchor", Generation: before,
		Snapshot: ReconcileSnapshot{Enabled: true, Settled: true},
	}); err != nil {
		t.Fatal(err)
	}
	w.reorg(t, threeRoots()...)
	after, err := source.generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.ReorgAnchor == after.ReorgAnchor || sameGeneration(before, after) {
		t.Fatalf("checkpoint anchor survived a reorg: before=%q after=%q", before.ReorgAnchor, after.ReorgAnchor)
	}
	r := newReconciler(w.nw.reconcileStore(), w.nw.services, newFakeSpends(), ReconcileConfig{}, w.nw.reconcile.lines, w.nw.logger)
	r.reorgStore = w.nw.reconcileStore()
	r.configurePersistence(context.Background(), &reconcilePersistence{
		path: path, policy: "reorg-anchor", source: source, restarting: true,
	})
	if snap := r.Snapshot(); snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
		t.Fatalf("reorged checkpoint marker did not force a re-walk: %+v", snap)
	}
}

package wallet

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"gorm.io/gorm"
)

func startAndWaitSettled(t *testing.T, nw *NodeWallet) {
	t.Helper()
	nw.reconcile.markScanned()
	if err := nw.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap := nw.ReconcileSnapshot()
		if snap.Settled && !snap.RepairActive() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reconciler did not settle: %+v", snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seedTerminalGenerationRow(t *testing.T, nw *NodeWallet, suffix string) uint {
	t.Helper()
	ctx := context.Background()
	if _, err := nw.inner.ListOutputs(ctx, wallet.ListOutputsArgs{Basket: wdk.BasketNameForChange}, "persist-test"); err != nil {
		t.Fatal(err)
	}
	users, err := nw.provider.UserEntity().Read().Find(ctx)
	if err != nil || len(users) != 1 {
		t.Fatalf("find wallet user: count=%d error=%v", len(users), err)
	}
	txid := fmt.Sprintf("%064x", 900_000+len(suffix))
	row := &entity.Transaction{
		UserID: users[0].ID, Status: wdk.TxStatusCompleted, Reference: "persist-" + suffix,
		Description: "settled generation row", Version: 1, TxID: &txid,
	}
	if err := nw.provider.TransactionEntity().Create(ctx, row); err != nil {
		t.Fatal(err)
	}
	rows, err := nw.provider.TransactionEntity().Read().Reference().Equals(row.Reference).Find(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("find generation row: count=%d error=%v", len(rows), err)
	}
	return rows[0].ID
}

func TestSettledReconcilerRestoresAcrossRestart(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	seedTerminalGenerationRow(t, nw, "matching")
	startAndWaitSettled(t, nw)
	statePath := nw.reconcile.settledPath
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settled state mode %o, want 600", info.Mode().Perm())
	}
	nw.Close()

	restarted := reopen()
	if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	snap := restarted.ReconcileSnapshot()
	if !snap.Settled || snap.RepairActive() || snap.RecheckingAfterRestart {
		t.Fatalf("restart did not restore settled state: %+v", snap)
	}
}

func TestSettledMarkerMismatchRechecksFailedRows(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	rowID := seedTerminalGenerationRow(t, nw, "failed-change")
	startAndWaitSettled(t, nw)
	nw.Close()

	restarted := reopen()
	failed := wdk.TxStatusFailed
	if err := restarted.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rowID, Status: &failed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	snap := restarted.ReconcileSnapshot()
	if snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
		t.Fatalf("changed failed row did not force a restart re-check: %+v", snap)
	}
}

func TestNewPendingRowAfterRestoreClearsSettledState(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	seedTerminalGenerationRow(t, nw, "before-live-change")
	startAndWaitSettled(t, nw)
	nw.Close()

	restarted := reopen()
	if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	if restarted.ReconcileSnapshot().RepairActive() {
		t.Fatal("matching marker did not restore before the live change")
	}
	rowID := seedTerminalGenerationRow(t, restarted, "after-restore")
	if restarted.ReconcileSnapshot().RepairActive() {
		t.Fatal("an unrelated completed row cleared restored settlement")
	}
	pending := wdk.TxStatusUnproven
	if err := restarted.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rowID, Status: &pending,
	}); err != nil {
		t.Fatal(err)
	}
	snap := restarted.ReconcileSnapshot()
	if snap.Settled || !snap.RepairActive() {
		t.Fatalf("new pending row did not clear restored settlement: %+v", snap)
	}
}

func TestWalletWriteRacingRestoreCannotPublishStaleSettlement(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	fundingTxID := fundStorageWallet(t, nw)
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(fundingTxID).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("find funding transaction: count=%d error=%v", len(rows), err)
	}
	completed := wdk.TxStatusCompleted
	if err := nw.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rows[0].ID, Status: &completed,
	}); err != nil {
		t.Fatal(err)
	}
	startAndWaitSettled(t, nw)
	nw.Close()

	restarted := reopen()
	writeReached, releaseWrite := make(chan struct{}), make(chan struct{})
	const callback = "anvil:test:restore-write-barrier"
	if err := restarted.provider.Database.DB.Callback().Update().
		After("anvil:reconcile:update").Before("gorm:update").Register(callback, func(*gorm.DB) {
		close(writeReached)
		<-releaseWrite
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.provider.Database.DB.Callback().Update().Remove(callback) })
	pending := wdk.TxStatusUnproven
	written := make(chan error, 1)
	go func() {
		written <- restarted.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
			ID: rows[0].ID, Status: &pending,
		})
	}()
	<-writeReached // the real write's before callback fired, but its transaction is still open

	reached, publish := make(chan struct{}), make(chan struct{})
	restarted.reconcile.beforeRestore = func() {
		close(reached)
		<-publish
	}
	started := make(chan error, 1)
	go func() {
		started <- restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends())
	}()
	<-reached // restore sampled the old generation while the writer was open
	close(releaseWrite)
	writeErr := <-written
	close(publish)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatalf("real wallet write during restore: %v", writeErr)
	}
	snap := restarted.ReconcileSnapshot()
	if snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
		t.Fatalf("racing wallet write restored stale settlement: %+v", snap)
	}
}

func TestWalletWriteRacingPersistCannotPublishStaleSettlement(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	fundingTxID := fundStorageWallet(t, nw)
	rows, err := nw.provider.TransactionEntity().Read().TxID().Equals(fundingTxID).Find(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("find funding transaction: count=%d error=%v", len(rows), err)
	}
	completed := wdk.TxStatusCompleted
	if err := nw.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rows[0].ID, Status: &completed,
	}); err != nil {
		t.Fatal(err)
	}
	startAndWaitSettled(t, nw)
	statePath := nw.reconcile.settledPath
	nw.Close()

	restarted := reopen()
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	writeReached, releaseWrite := make(chan struct{}), make(chan struct{})
	const callback = "anvil:test:persist-write-barrier"
	// The callback belongs to this test's provider. Its broadcaster may still
	// be using the registry when cleanup starts, so let it live until shutdown.
	if err := restarted.provider.Database.DB.Callback().Create().
		After("anvil:reconcile:create").Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if !isTransactionMutation(tx) {
			return
		}
		close(writeReached)
		<-releaseWrite
	}); err != nil {
		t.Fatal(err)
	}

	persistReached, publish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	restarted.reconcile.beforePersist = func() {
		once.Do(func() {
			close(persistReached)
			<-publish
		})
	}
	restarted.reconcile.markScanned()
	if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	<-persistReached // persistence sampled the settled generation

	written := make(chan error, 1)
	go func() {
		_, err := restarted.inner.CreateAction(context.Background(), wallet.CreateActionArgs{
			Description: "persist interleaving write",
			Outputs: []wallet.CreateActionOutput{{
				LockingScript: []byte{0x51}, Satoshis: 1_000, OutputDescription: "persist interleaving output",
			}},
		}, "persist-test")
		written <- err
	}()
	<-writeReached // the toolbox unit of work is open and its create callback fired
	close(publish)
	if snap := restarted.ReconcileSnapshot(); snap.Settled {
		t.Fatalf("in-flight wallet write was published as settled: %+v", snap)
	}
	close(releaseWrite)
	if err := <-written; err != nil {
		t.Fatalf("real toolbox transaction during persistence: %v", err)
	}
	if snap := restarted.ReconcileSnapshot(); snap.Settled {
		t.Fatalf("committed wallet write left stale settlement visible: %+v", snap)
	}
}

func TestRolledBackWalletWriteLeavesNoMutationInFlight(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	rowID := seedTerminalGenerationRow(t, nw, "rollback")
	const callback = "anvil:test:wallet-write-rollback"
	rollback := errors.New("injected wallet write rollback")
	if err := nw.provider.Database.DB.Callback().Update().
		After("gorm:update").Before("gorm:commit_or_rollback_transaction").Register(callback, func(tx *gorm.DB) {
		if isTransactionMutation(tx) {
			tx.AddError(rollback)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.provider.Database.DB.Callback().Update().Remove(callback) })
	pending := wdk.TxStatusUnproven
	err := nw.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rowID, Status: &pending,
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("rolled-back toolbox update error = %v, want %v", err, rollback)
	}
	if inFlight := nw.reconcile.inFlight.Load(); inFlight != 0 {
		t.Fatalf("rolled-back toolbox update left %d writes in flight", inFlight)
	}
}

func TestSettledMarkerWriteFailureNeverPublishesSettled(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	seedTerminalGenerationRow(t, nw, "unwritable-marker")
	nw.reconcile.settledPath = t.TempDir() + "/missing/settled.json"
	nw.reconcile.markScanned()
	if err := nw.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for nw.ReconcileSnapshot().Cycles == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	snap := nw.ReconcileSnapshot()
	if snap.Cycles == 0 {
		t.Fatal("reconciler did not run")
	}
	if snap.Settled || !snap.RepairActive() {
		t.Fatalf("failed marker write published settlement: %+v", snap)
	}
}

func TestMissingAndCorruptSettledMarkersRecheckWithoutCrash(t *testing.T) {
	for _, tc := range []struct {
		name        string
		breakMarker func(string) error
	}{
		{name: "missing", breakMarker: os.Remove},
		{name: "corrupt", breakMarker: func(path string) error { return os.WriteFile(path, []byte("{"), 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
			seedTerminalGenerationRow(t, nw, tc.name)
			startAndWaitSettled(t, nw)
			path := nw.reconcile.settledPath
			nw.Close()
			if err := tc.breakMarker(path); err != nil {
				t.Fatal(err)
			}
			restarted := reopen()
			if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
				t.Fatal(err)
			}
			snap := restarted.ReconcileSnapshot()
			if snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
				t.Fatalf("%s marker did not re-check: %+v", tc.name, snap)
			}
		})
	}
}

func TestGenerationChangesWheneverGeneratedRowEntersAPass(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	seedTerminalGenerationRow(t, nw, "property-base")
	source := &providerGenerationSource{
		provider: nw.provider, identityKey: nw.reconcile.identityKey, headers: nw.services.headerStore,
	}
	rng := rand.New(rand.NewSource(397))
	statuses := append([]wdk.TxStatus{wdk.TxStatusFailed}, reconcileScope...)
	for i := 0; i < 32; i++ {
		rowID := seedTerminalGenerationRow(t, nw, fmt.Sprintf("generated-%d-%d", i, rng.Int63()))
		before, err := source.generation(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		status := statuses[rng.Intn(len(statuses))]
		if err := nw.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
			ID: rowID, Status: &status,
		}); err != nil {
			t.Fatal(err)
		}
		after, err := source.generation(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if sameGeneration(before, after) {
			t.Fatalf("iteration %d: entering status %s did not change the generation", i, status)
		}
	}
}

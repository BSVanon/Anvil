package wallet

import (
	"context"
	"encoding/json"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reorgStore is the toolbox storage as the reconciler's reorg handling uses
// it (reconcile_reorg.go): the toolbox's canonical reorg handler, and reads
// of known-transaction rows through its read API. No SQL.
type reorgStore interface {
	// HandleReorg is the toolbox's own reorg handler: every known
	// transaction whose proof names one of the orphaned blocks (display hex)
	// loses its proof and moves to status reorg. The wallet's transaction
	// rows are not changed (go-wallet-toolbox v0.192.3,
	// storage.Provider.HandleReorg).
	HandleReorg(ctx context.Context, orphanedBlockHashes []string) error
	// ProvenPage pages the known transactions whose proof names a block at a
	// height from from to to, both included, in txid order.
	ProvenPage(ctx context.Context, from, to uint32, offset, limit int) ([]*entity.KnownTx, error)
	// ReorgPage pages the known transactions in status reorg, in txid order.
	ReorgPage(ctx context.Context, offset, limit int) ([]*entity.KnownTx, error)
	// ReorgCount counts the known transactions in status reorg.
	ReorgCount(ctx context.Context) (int64, error)
}

var _ reorgStore = providerReconcileStore{}

func (s providerReconcileStore) HandleReorg(ctx context.Context, orphanedBlockHashes []string) error {
	return s.provider.HandleReorg(ctx, orphanedBlockHashes)
}

func (s providerReconcileStore) ProvenPage(ctx context.Context, from, to uint32, offset, limit int) ([]*entity.KnownTx, error) {
	return s.provider.KnownTxEntity().Read().BlockHeight().Between(from, to).Paged(limit, offset, false).Find(ctx)
}

func (s providerReconcileStore) ReorgPage(ctx context.Context, offset, limit int) ([]*entity.KnownTx, error) {
	return s.provider.KnownTxEntity().Read().Status().Equals(wdk.ProvenTxStatusReorg).Paged(limit, offset, false).Find(ctx)
}

func (s providerReconcileStore) ReorgCount(ctx context.Context) (int64, error) {
	return s.provider.KnownTxEntity().Read().Status().Equals(wdk.ProvenTxStatusReorg).Count(ctx)
}

// Keys of the reorg handling's state, in the toolbox key-value table.
const (
	reconcileReorgCheckKey  = reconcileKeyPrefix + "reorg.checked"
	reconcileReorgCursorKey = reconcileKeyPrefix + "reorg.cursor"
)

// reorgCheck is the missed-feed catch-up's checkpoint (reconcile_reorg.go):
// every stored proof at or below Height was last checked against a local
// chain holding Hash at Height. No Hash marks a window check: the proofs from
// a window below Height are checked again. Offset is how far the running
// check has paged, when it spans cycles.
type reorgCheck struct {
	Height uint32 `json:"height"`
	Hash   string `json:"hash"`
	Offset int    `json:"offset,omitempty"`
}

// readReorgCheck reads the checkpoint. None, or an unreadable one, is a
// window check at height 0: every stored proof is checked again.
func readReorgCheck(ctx context.Context, store reconcileStore) (reorgCheck, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileReorgCheckKey)
	if err != nil || !ok {
		return reorgCheck{}, err
	}
	var check reorgCheck
	if json.Unmarshal(value, &check) != nil || check.Offset < 0 {
		return reorgCheck{}, nil
	}
	return check, nil
}

func writeReorgCheck(ctx context.Context, store reconcileStore, check reorgCheck) error {
	value, err := json.Marshal(check)
	if err != nil {
		return err
	}
	return store.SetKeyValue(ctx, reconcileReorgCheckKey, value)
}

// reorgCursor is the reorg pass's place among the known rows in status
// reorg (reconcile_reorg_pass.go). Mid marks a pass in progress, at Offset;
// Dirty, a pass that failed a transaction. Start is how many rows were in
// status reorg when the pass began, and Left how many its own verdicts have
// moved out since. Due marks a pass to start at once from the first row: a
// reorg was handed to the toolbox, or the last pass's rows moved under it.
// No cursor, or one neither Mid nor Due, is a pass to start when one is due.
type reorgCursor struct {
	Mid    bool  `json:"mid,omitempty"`
	Offset int   `json:"offset,omitempty"`
	Dirty  bool  `json:"dirty,omitempty"`
	Due    bool  `json:"due,omitempty"`
	Start  int64 `json:"start,omitempty"`
	Left   int   `json:"left,omitempty"`
}

// readReorgCursor reads the cursor. An unreadable one restarts the pass,
// marked dirty.
func readReorgCursor(ctx context.Context, store reconcileStore) (reorgCursor, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileReorgCursorKey)
	if err != nil || !ok {
		return reorgCursor{}, err
	}
	var cursor reorgCursor
	if json.Unmarshal(value, &cursor) != nil || cursor.Offset < 0 || cursor.Start < 0 || cursor.Left < 0 {
		return reorgCursor{Dirty: true}, nil
	}
	return cursor, nil
}

func writeReorgCursor(ctx context.Context, store reconcileStore, cursor reorgCursor) error {
	value, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	return store.SetKeyValue(ctx, reconcileReorgCursorKey, value)
}

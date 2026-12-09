package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileScope is the wallet transactions the reconciler examines: sent and
// waiting to be sent. unsigned and nosend actions belong to abandoned.go.
//
// The toolbox's ListTransactions is not used for this: its status filter is
// read as known-transaction statuses, and it reads every matching row in one
// call. These reads go through the toolbox's own read API, in bounded pages.
var reconcileScope = []wdk.TxStatus{
	wdk.TxStatusUnproven, wdk.TxStatusSending, wdk.TxStatusUnprocessed,
	wdk.TxStatusNonFinal, wdk.TxStatusUnfail,
}

func inReconcileScope(status wdk.TxStatus) bool {
	for _, s := range reconcileScope {
		if s == status {
			return true
		}
	}
	return false
}

// reconcileReadChunk bounds every IN list the reconciler reads with.
const reconcileReadChunk = 100

// Keys the reconciler keeps in the toolbox's key-value table.
const (
	reconcileKeyPrefix   = "anvil.wallet.reconcile."
	reconcileCursorKey   = reconcileKeyPrefix + "cursor"
	reconcileDeadPrefix  = reconcileKeyPrefix + "dead."
	reconcileSweepPrefix = reconcileKeyPrefix + "sweep."
	// The failed-transaction backfill's own cursor (reconcile_backfill.go).
	reconcileFillCursorKey = reconcileKeyPrefix + "relinquish.cursor"
	// One marker per stranded outpoint, and their count (reconcile_stranded.go).
	reconcileStrandedPrefix = reconcileKeyPrefix + "stranded."
	reconcileStrandedCount  = reconcileKeyPrefix + "stranded_count"
)

// reconcileStore is the toolbox storage as the reconciler uses it: reads
// through the toolbox's read API, its key-value table, its external status
// update, and the wallet's canonical relinquishOutput. Nothing else in the
// storage is written.
type reconcileStore interface {
	PendingPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error)
	PendingCount(ctx context.Context) (int64, error)
	// FailedPage and FailedCount page the wallet's failed transactions, by id.
	FailedPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error)
	FailedCount(ctx context.Context) (int64, error)
	// TxOutputs pages the outputs of the wallet transaction row txRowID, by id.
	TxOutputs(ctx context.Context, txRowID uint, offset, limit int) ([]*entity.Output, error)
	// UserUTXOs reads the fundable-index rows of outputIDs, by output id.
	UserUTXOs(ctx context.Context, outputIDs []uint) (map[uint]*entity.UserUTXO, error)
	// RelinquishOutput is the wallet's relinquishOutput for txid's output
	// vout, in basket ("" for any basket).
	RelinquishOutput(ctx context.Context, basket, txid string, vout uint32) error
	WalletTxs(ctx context.Context, txids []string) (map[string]*entity.Transaction, error)
	KnownTxs(ctx context.Context, txids []string) (map[string]*entity.KnownTx, error)
	OldestSweep(ctx context.Context, description string) (*entity.Transaction, error)
	NewerSweep(ctx context.Context, description string, thanID uint, youngSince time.Time) (bool, error)
	GetKeyValue(ctx context.Context, key string) ([]byte, bool, error)
	SetKeyValue(ctx context.Context, key string, value []byte) error
	ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent) ([]wdk.TxSynchronizedStatus, error)
}

// providerReconcileStore is reconcileStore over the toolbox storage
// provider, and the wallet's relinquishOutput (reconcile_store_outputs.go).
type providerReconcileStore struct {
	provider     *storage.Provider
	relinquisher outputRelinquisher
}

func (s providerReconcileStore) PendingPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error) {
	return s.provider.TransactionEntity().Read().Status().In(reconcileScope...).Paged(limit, offset, false).Find(ctx)
}

func (s providerReconcileStore) PendingCount(ctx context.Context) (int64, error) {
	return s.provider.TransactionEntity().Read().Status().In(reconcileScope...).Count(ctx)
}

// WalletTxs reads the wallet's own transaction rows for txids, in chunks.
func (s providerReconcileStore) WalletTxs(ctx context.Context, txids []string) (map[string]*entity.Transaction, error) {
	found := make(map[string]*entity.Transaction, len(txids))
	for start := 0; start < len(txids); start += reconcileReadChunk {
		chunk := txids[start:min(start+reconcileReadChunk, len(txids))]
		rows, err := s.provider.TransactionEntity().Read().TxID().In(chunk...).Find(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row != nil && row.TxID != nil {
				if have, ok := found[*row.TxID]; !ok || row.ID < have.ID {
					found[*row.TxID] = row
				}
			}
		}
	}
	return found, nil
}

// KnownTxs reads the toolbox's known-transaction rows for txids, in chunks.
func (s providerReconcileStore) KnownTxs(ctx context.Context, txids []string) (map[string]*entity.KnownTx, error) {
	found := make(map[string]*entity.KnownTx, len(txids))
	for start := 0; start < len(txids); start += reconcileReadChunk {
		chunk := txids[start:min(start+reconcileReadChunk, len(txids))]
		rows, err := s.provider.KnownTxEntity().Read().TxIDs(chunk...).Find(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row != nil {
				found[row.TxID] = row
			}
		}
	}
	return found, nil
}

// OldestSweep is the pending identity-coin sweep with this exact description
// created first, or nil.
func (s providerReconcileStore) OldestSweep(ctx context.Context, description string) (*entity.Transaction, error) {
	rows, err := s.provider.TransactionEntity().Read().Status().In(reconcileScope...).
		Labels().ContainAny(sweepLabel).DescriptionContains().Equals(description).Paged(1, 0, false).Find(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// NewerSweep reports whether the wallet holds a sweep with this exact
// description, created after the row thanID, that is still in flight:
// created at or after youngSince, whatever its status. A re-post of the
// older sweep must not race it. A newer sweep created before youngSince does
// not count, pending or not: a coin left with several stale pending sweeps
// is what the re-post is for.
func (s providerReconcileStore) NewerSweep(ctx context.Context, description string, thanID uint, youngSince time.Time) (bool, error) {
	young, err := s.provider.TransactionEntity().Read().Labels().ContainAny(sweepLabel).
		DescriptionContains().Equals(description).Since(youngSince, entity.SinceFieldCreatedAt).Paged(1, 0, true).Find(ctx)
	if err != nil {
		return false, err
	}
	return len(young) == 1 && young[0] != nil && young[0].ID > thanID, nil
}

func (s providerReconcileStore) GetKeyValue(ctx context.Context, key string) ([]byte, bool, error) {
	return s.provider.GetKeyValue(ctx, key)
}

func (s providerReconcileStore) SetKeyValue(ctx context.Context, key string, value []byte) error {
	return s.provider.SetKeyValue(ctx, key, value)
}

func (s providerReconcileStore) ProcessExternalTxStatusUpdate(ctx context.Context, ev wdk.BroadcastStatusEvent) ([]wdk.TxSynchronizedStatus, error) {
	return s.provider.ProcessExternalTxStatusUpdate(ctx, ev)
}

// DeadTxRecord is the reconciler's persisted proof that a wallet transaction
// can never be mined. It is written before the toolbox is told to fail the
// transaction, so a crash between the two repeats harmlessly.
//
// Root is the conflicting transaction mined at Depth confirmations (when the
// record was written) that spends one of the dead transaction's inputs, or of
// an ancestor's. RootBlock and RootHeight pin Root's block, as Root's checked
// proof named it from local headers: its hash in display hex and its height.
// Ancestor names the dead wallet parent for a dead-ancestor verdict, whose
// record copies its parent record's pin; it is empty for a direct conflict.
// Every write and release that rests on a dead ancestor checks that pin
// first, and a child counts a parent's record only while it holds
// (reconcile_pin.go); a record with no pin never holds. Backfill marks a
// record the backfill wrote for a transaction the toolbox had already failed
// by itself (reconcile_backfill.go).
type DeadTxRecord struct {
	Root       string    `json:"root"`
	Depth      int       `json:"depth"`
	RootBlock  string    `json:"root_block,omitempty"`
	RootHeight uint32    `json:"root_height,omitempty"`
	Ancestor   string    `json:"ancestor,omitempty"`
	At         time.Time `json:"at"`
	Backfill   bool      `json:"backfill,omitempty"`
}

// DeadTxHandler is told of every transaction the reconciler failed as dead,
// after the toolbox applied the failure. The failure keeps T's inputs
// claimed and leaves T's outputs as they are; the handler is where a later
// step releases them from funding. It is called from the verdict workers,
// so several calls may run at once.
type DeadTxHandler func(ctx context.Context, txid string, record DeadTxRecord)

func readDeadRecord(ctx context.Context, store reconcileStore, txid string) (*DeadTxRecord, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileDeadPrefix+txid)
	if err != nil || !ok {
		return nil, err
	}
	var record DeadTxRecord
	if err := json.Unmarshal(value, &record); err != nil {
		return nil, fmt.Errorf("unreadable dead-transaction record: %w", err)
	}
	if record.Root == "" {
		return nil, errors.New("dead-transaction record names no conflict")
	}
	return &record, nil
}

func writeDeadRecord(ctx context.Context, store reconcileStore, txid string, record DeadTxRecord) error {
	value, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return store.SetKeyValue(ctx, reconcileDeadPrefix+txid, value)
}

// ReadDeadRecord returns the reconciler's dead-transaction record for txid,
// or nil when it holds none.
func (nw *NodeWallet) ReadDeadRecord(ctx context.Context, txid string) (*DeadTxRecord, error) {
	if nw == nil || nw.provider == nil {
		return nil, errors.New("no wallet storage")
	}
	_, key, err := walletTxID(txid)
	if err != nil {
		return nil, err
	}
	return readDeadRecord(ctx, nw.reconcileStore(), key)
}

// reconcileCursor is the cycle's place in the pending scope, kept in the
// toolbox key-value table. LastID is the id of the last row the pass
// examined (0: the pass has examined none); Offset is that row's scope
// offset plus one, a hint the next cycle checks (reconcile_load.go, seek).
// Dirty marks a pass that failed a transaction, so another full pass follows
// before the wallet counts as settled.
type reconcileCursor struct {
	Offset int  `json:"offset"`
	LastID uint `json:"last_id,omitempty"`
	Dirty  bool `json:"dirty,omitempty"`
}

// readCursor reads the cursor. An unreadable value restarts the pass, marked
// dirty, so the wallet is not called settled on the strength of it. A cursor
// with an offset and no last id, an earlier release's, restarts the pass
// from the first row, keeping its dirty mark.
func readCursor(ctx context.Context, store reconcileStore) (reconcileCursor, error) {
	return readCursorAt(ctx, store, reconcileCursorKey)
}

func writeCursor(ctx context.Context, store reconcileStore, cursor reconcileCursor) error {
	return writeCursorAt(ctx, store, reconcileCursorKey, cursor)
}

// readCursorAt reads the cursor kept at key: the pending pass's, or the
// backfill's (reconcileFillCursorKey), which follows the same rules.
func readCursorAt(ctx context.Context, store reconcileStore, key string) (reconcileCursor, error) {
	value, ok, err := store.GetKeyValue(ctx, key)
	if err != nil || !ok {
		return reconcileCursor{}, err
	}
	var cursor reconcileCursor
	if json.Unmarshal(value, &cursor) != nil || cursor.Offset < 0 {
		return reconcileCursor{Dirty: true}, nil
	}
	if cursor.LastID == 0 {
		cursor.Offset = 0
	}
	return cursor, nil
}

func writeCursorAt(ctx context.Context, store reconcileStore, key string, cursor reconcileCursor) error {
	value, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	return store.SetKeyValue(ctx, key, value)
}

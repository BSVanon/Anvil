package wallet

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"gorm.io/gorm"
)

type conflictVerdictKey struct{}
type advertWriteKey struct{}

type checkedConflict struct {
	cache *reconcileVerdictCache
	txid  string
}

// applyAdvertConflict holds the posting verdict through the toolbox recheck.
// A poster with no reconciler installed supplies its status answer on this call only.
func applyAdvertConflict(ctx context.Context, cache *reconcileVerdictCache, event wdk.BroadcastStatusEvent, scopedStatus bool,
	apply func(context.Context, wdk.BroadcastStatusEvent) bool,
) (ok bool) {
	if !cache.hold(event.TxID) {
		return false
	}
	defer func() { cache.release(event.TxID, ok) }()
	verdict := checkedConflict{txid: event.TxID}
	if scopedStatus {
		verdict.cache = cache
	}
	return apply(context.WithValue(ctx, conflictVerdictKey{}, verdict), event)
}

func heldConflictStatus(ctx context.Context, txid string) (wdk.TxStatusDetail, bool) {
	if verdict, ok := ctx.Value(conflictVerdictKey{}).(checkedConflict); ok && verdict.txid == txid {
		return verdict.cache.StatusFor(txid)
	}
	return wdk.TxStatusDetail{}, false
}

type advertWriteCheck struct {
	pin     nodepost.ProofPin
	release func()
	moved   bool
}

func checkedAdvertWrite(ctx context.Context, pin nodepost.ProofPin, write func(context.Context) error) error {
	check := &advertWriteCheck{pin: pin}
	defer func() {
		if check.release != nil {
			check.release()
		}
	}()
	err := write(context.WithValue(ctx, advertWriteKey{}, check))
	if check.moved {
		// InternalizeAction can return Accepted even if its mined update failed.
		return nodepost.ErrProofMoved
	}
	return err
}

func registerVerdictWriteCheck(provider *storage.Provider) error {
	checkWrite := func(tx *gorm.DB) {
		ctx := tx.Statement.Context
		check, ok := ctx.Value(advertWriteKey{}).(*advertWriteCheck)
		if !ok || check.release != nil || tx.Error != nil {
			return
		}
		if !check.moved {
			check.release = check.pin(ctx)
			check.moved = check.release == nil
		}
		if check.moved {
			_ = tx.AddError(nodepost.ErrProofMoved)
		}
	}
	callbacks := provider.Database.DB.Callback()
	return errors.Join(
		callbacks.Update().Before("gorm:update").Register("anvil:conflict-pin", checkWrite),
		callbacks.Create().Before("gorm:create").Register("anvil:advert-pin", checkWrite),
		callbacks.Delete().Before("gorm:delete").Register("anvil:advert-pin", checkWrite),
	)
}

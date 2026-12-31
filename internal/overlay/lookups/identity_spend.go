package lookups

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var identitySpendUnresolved atomic.Uint64 // identity_spend_unresolved

// OutputSpent cleans up after storage records the spend evidence.
func (s *IdentityLookupService) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	if payload == nil {
		return ctx.Err()
	}
	return s.OutputNoLongerRetainedInHistory(ctx, payload.Outpoint, payload.Topic)
}

// OutputNoLongerRetainedInHistory also fences a late admission of this output.
func (s *IdentityLookupService) OutputNoLongerRetainedInHistory(ctx context.Context, op *transaction.Outpoint, topic string) error {
	if err := ctx.Err(); err != nil || topic != topics.IdentityTopicName || op == nil {
		return err
	}
	w := s.writer
	at := time.Now().Unix()
	return w.applyEvent(func(rev storage.TopicRevision) error {
		return w.cleanupSpend(ctx, op, at, rev)
	})
}

// resolvePendingIdentitySpend applies the full admission check to the exact
// stored transaction. Boot can supply the focus already read by the scan.
// An empty id without a refusal leaves the evidence pending.
func (w *identityWriter) resolvePendingIdentitySpend(ctx context.Context, op *transaction.Outpoint, tx *transaction.Transaction) (id string, refused bool, err error) {
	if tx == nil {
		tx, err = w.store.CompletionTransaction(&op.Txid)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, ctxErr
	}
	if errors.Is(err, storage.ErrUnreadableCompletionBEEF) {
		return "", false, nil
	}
	if err != nil || tx == nil {
		return "", false, err
	}
	_, verdict := topics.CheckIdentityOutput(ctx, tx, op.Index)
	switch verdict.Kind {
	case topics.Admit:
		id, err := identityRevelationIDFromScript(*tx.Outputs[op.Index].LockingScript)
		return id, false, err
	case topics.NotIdentity, topics.Refused:
		return "", true, nil
	default:
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		return "", false, errIdentityAdmissionTransient
	}
}

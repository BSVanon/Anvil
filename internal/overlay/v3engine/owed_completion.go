package v3engine

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const completionPendingCode = "index_completion_pending"
const owedCorrectionTimeout = 5 * time.Second

// ErrCompletionBusy means a request must retry rather than wait for replay.
var ErrCompletionBusy = errors.New(completionPendingCode)

// CompletionPendingRefusal is shared by both submit HTTP contracts.
func CompletionPendingRefusal() CompleteRefusal {
	return CompleteRefusal{Status: http.StatusServiceUnavailable, Code: completionPendingCode, Text: overlayctx.IndexCompletionPending}
}

var errCompletionPanic = &errclass.FixedClass{Class: "panic", Message: "lookup callback panicked"}

// spentRetainingLookup is the optional lookup capability used during replay.
type spentRetainingLookup interface{ RetainsSpent() bool }

func retainsSpent(service engine.LookupService) bool {
	retaining, ok := service.(spentRetainingLookup)
	return ok && retaining.RetainsSpent()
}

func (c countingLookup) RetainsSpent() bool { return retainsSpent(c.inner) }
func (d detachedLookup) RetainsSpent() bool { return retainsSpent(d.inner) }

// The completeness wrappers promote the same capability.
var (
	_ spentRetainingLookup = (*countingCompleteLookup)(nil)
	_ spentRetainingLookup = detachedCompleteLookup{}
)

type owedReplayKey struct{}

// replayCancellation carries the caller's lifetime without its request values.
type replayCancellation struct{ context.Context }

func (replayCancellation) Value(any) any { return nil }

func (c countingLookup) stateChange(ctx context.Context, topic string, retried func() bool, change func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if retried == nil || !retried() {
				_ = c.markDirty(topic)
			}
			panic(recovered)
		}
	}()
	err = change()
	if err == nil {
		return nil
	}
	if retried == nil || !retried() {
		if markerErr := c.markDirty(topic); markerErr != nil {
			err = errors.Join(err, markerErr)
		}
	}
	if topic == "" {
		topic = c.failureTopic()
	}
	return c.recordCallbackError(ctx, topic, err)
}

func (c countingLookup) retriesAdmission(ctx context.Context, payload *engine.OutputAdmittedByTopic) bool {
	if payload == nil {
		return false
	}
	if ctx != nil && ctx.Value(owedReplayKey{}) != nil {
		return true
	}
	if c.index == nil || c.index.store == nil {
		return false
	}
	_, _, txid, err := transaction.ParseBeef(payload.AtomicBEEF)
	if err != nil || txid == nil {
		return false
	}
	owed, err := c.index.store.HasOwed(payload.Topic, txid)
	return err == nil && owed
}

func (c countingLookup) retriesRemoval(ctx context.Context, topic string, point *transaction.Outpoint) bool {
	if point == nil {
		return false
	}
	if ctx != nil && ctx.Value(owedReplayKey{}) != nil {
		return true
	}
	if c.completion == nil {
		return false
	}
	return c.completion.coversRemoval(topic, point)
}

func (c countingLookup) recordCallbackError(ctx context.Context, topic string, err error) error {
	// The replay worker logs its attempt error separately.
	if ctx != nil && ctx.Value(owedReplayKey{}) != nil {
		return err
	}
	c.reg.RecordLookupError(topic, err)
	return health.MarkLoggedLookupError(err)
}

var errDeclaredLookupUnavailable = &errclass.FixedClass{
	Class: "declared_lookup_unavailable", Message: "declared lookup unavailable for this boot",
}

var errBuiltinLookupUnavailable = &errclass.FixedClass{
	Class: "builtin_lookup_unavailable", Message: "built-in topic lookup is not enabled",
}

type owedCompletion struct {
	lookupDB        *leveldb.DB
	declarationsDir string
	store           *storage.Storage
	coord           *intentCoordinator
	logger          *slog.Logger
	active          sync.Map
	bootStats       CompletionBootStats

	submitMu   sync.Mutex
	submitting map[storage.OwedPair]int

	retryMu sync.Mutex
	retries map[storage.OwedPair]owedRetry
}

func newOwedCompletion(store *storage.Storage, coord *intentCoordinator, logger *slog.Logger) *owedCompletion {
	return &owedCompletion{
		store: store, coord: coord, logger: logger,
		submitting: make(map[storage.OwedPair]int),
		retries:    make(map[storage.OwedPair]owedRetry),
	}
}

func completionFor(eng *engine.Engine) *owedCompletion {
	if eng == nil {
		return nil
	}
	store, _ := eng.Storage.(detachedStorage)
	return store.completion
}

// trackSubmit keeps owed replay out of the engine's original callback window.
// Overlapping engine calls each hold a reference until they return or panic.
func (c *owedCompletion) trackSubmit(topics []string, txid *chainhash.Hash) func() {
	if c == nil || txid == nil {
		return func() {}
	}
	c.submitMu.Lock()
	for _, topic := range topics {
		c.submitting[storage.OwedPair{Topic: topic, Txid: *txid}]++
	}
	c.submitMu.Unlock()
	return func() {
		c.submitMu.Lock()
		defer c.submitMu.Unlock()
		for _, topic := range topics {
			pair := storage.OwedPair{Topic: topic, Txid: *txid}
			c.submitting[pair]--
			if c.submitting[pair] == 0 {
				delete(c.submitting, pair)
			}
		}
	}
}

func (c *owedCompletion) readIdleOwed(pair storage.OwedPair) (*storage.OwedRecord, error) {
	c.submitMu.Lock()
	defer c.submitMu.Unlock()
	if c.submitting[pair] != 0 {
		return nil, ErrCompletionBusy
	}
	return c.store.ReadOwed(pair)
}

// CompleteOwed runs one nonblocking completion attempt for a topic and txid.
func (c *owedCompletion) CompleteOwed(ctx context.Context, eng *engine.Engine, pair storage.OwedPair, afterSubmit bool) error {
	return c.completeOwed(ctx, eng, pair, afterSubmit, false)
}

func (c *owedCompletion) completeOwed(ctx context.Context, eng *engine.Engine, pair storage.OwedPair, afterSubmit, repair bool) error {
	flight := new(owedFlight)
	if _, busy := c.active.LoadOrStore(pair, flight); busy {
		return ErrCompletionBusy
	}
	defer func() {
		c.submitMu.Lock()
		defer c.submitMu.Unlock()
		c.active.Delete(pair)
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	services := owedLookups(eng)
	if err := c.checkOwedLookup(pair.Topic, services); err != nil {
		return err
	}
	record, err := c.readIdleOwed(pair)
	if errors.Is(err, storage.ErrUndecodableOwed) {
		return c.dropUndecodable(eng, pair)
	}
	if err != nil || record == nil {
		return err
	}

	// Replay carries only the original admission values. In particular a
	// re-sent request's token, visibility and spend notices cannot reach S4.
	replay := context.WithValue(replayCancellation{ctx}, owedReplayKey{}, true)
	replay = context.WithValue(replay, owedAttemptTime{}, completionAttemptTime(ctx))
	if record.Intent != nil {
		caller, _ := overlayctx.IntentTokenFromContext(ctx)
		if c.coord.owns(*record.Intent) && !(afterSubmit && caller == *record.Intent) {
			return ErrCompletionBusy
		}
		replay = overlayctx.WithIntentToken(replay, *record.Intent)
	}
	if record.BootSweep {
		replay = overlayctx.WithBootAdmission(replay)
	}
	if record.BEEFLength != nil {
		replay = overlayctx.WithAdmissionBEEFLength(replay, *record.BEEFLength)
	}

	if err := c.store.RepairOwedPrimaryKeys(pair, record); err != nil {
		return err
	}
	children, err := c.replayOutputs(replay, pair, record, services, flight, repair)
	if err != nil {
		return err
	}
	for _, parent := range record.Parents {
		err := c.store.UnionConsumedBy(replay, parent, pair.Topic, children)
		if storage.IsDamagedCompletionOutput(err) {
			err = c.store.DropDamagedParent(pair, *parent)
		}
		if err != nil {
			return err
		}
	}
	if service := c.coord.services[pair.Topic]; service != nil {
		switch {
		case record.BootSweep:
			err = service.ReconcileSweptAttempt(pair.Txid)
		case record.Intent != nil:
			err = service.ReconcileCompletedAttempt(pair.Txid, *record.Intent)
		}
		if err != nil {
			return err
		}
	}
	return c.store.SettleOwed(replay, &overlay.AppliedTransaction{Topic: pair.Topic, Txid: &pair.Txid}, c.missingDeclaredLookup(eng, pair.Topic))
}

func (c *owedCompletion) recheckOutput(ctx context.Context, pair storage.OwedPair, point *transaction.Outpoint, services []owedLookup, admissionAttempted bool, attempt *owedReplayAttempt) (bool, error) {
	if admissionAttempted {
		// An attempted admission may have written a stale row. Give the
		// correction its own deadline and preserve the replay values.
		correction, cancel := context.WithTimeout(context.WithoutCancel(ctx), owedCorrectionTimeout)
		defer cancel()
		ctx = correction
	}
	present, spent, spender, err := c.store.CompletionOutput(pair.Topic, point)
	if err != nil || (present && !spent) {
		return present, err
	}
	return present, c.correctOutput(ctx, pair, point, services, present, spender, attempt)
}

func (c *owedCompletion) correctOutput(ctx context.Context, pair storage.OwedPair, point *transaction.Outpoint, services []owedLookup, present bool, spender *chainhash.Hash, attempt *owedReplayAttempt) error {
	var beef []byte
	var err error
	if present {
		beef, err = c.store.CompletionAtomicBEEF(spender)
		if errors.Is(err, storage.ErrUnreadableCompletionBEEF) {
			added, writeErr := c.recordAbandonedLookup(pair, storage.AbandonedLookup{
				Vout: point.Index, ErrorClass: storage.AbandonmentUnreadableSpendBEEF, SpendingTxid: spender,
			})
			err = c.reportAbandonment(storage.AbandonmentUnreadableSpendBEEF, added, writeErr)
		}
		if err != nil {
			return err
		}
	}
	for _, service := range services {
		if attempt != nil && attempt.abandonedCorrection(point.Index, service.name) {
			declared := c.coord.services[pair.Topic]
			if declared != nil && declared.CompletionServiceName() == service.name && attempt.abandonedDamage(point.Index, service.name) {
				err = errors.Join(err, declared.ConfirmDamagedCompletionRecord(point))
			}
			continue
		}
		callbackErr := c.call(ctx, func() error {
			if !present {
				return service.OutputNoLongerRetainedInHistory(ctx, point, pair.Topic)
			}
			return service.OutputSpent(ctx, &engine.OutputSpent{
				Topic: pair.Topic, Outpoint: point, SpendingTxid: spender, SpendingAtomicBEEF: beef,
			})
		})
		if attempt != nil {
			callbackErr = c.disposition(ctx, pair, point, service.name, callbackErr, attempt, true)
		}
		err = errors.Join(err, callbackErr)
	}
	return err
}

func (c *owedCompletion) call(ctx context.Context, callback func() error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			c.logger.Warn("overlay completion callback panicked", "error_class", "panic")
			err = errCompletionPanic
		}
	}()
	return callback()
}

func (c *owedCompletion) logFailure(err error) {
	if err != nil && !errors.Is(err, ErrCompletionBusy) {
		c.logger.Warn("overlay completion attempt failed", "error_class", errclass.ErrorClass(err))
	}
}

func (c *owedCompletion) submitTopics(ctx context.Context, eng *engine.Engine, topics []string, txid *chainhash.Hash, afterSubmit bool) error {
	if c == nil || txid == nil {
		return nil
	}
	for _, topic := range topics {
		owed, err := c.store.HasOwed(topic, txid)
		if err != nil || !owed {
			c.logFailure(err)
			continue
		}
		pair := storage.OwedPair{Topic: topic, Txid: *txid}
		err = c.CompleteOwed(ctx, eng, pair, afterSubmit)
		if errors.Is(err, ErrCompletionBusy) && !afterSubmit {
			return err
		}
		c.logFailure(err)
	}
	return nil
}

package spendwatch

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/flightgroup"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"golang.org/x/sync/singleflight"
)

const (
	StatusSpent   = "spent"
	StatusUnspent = "unspent"
	StatusUnknown = "unknown"

	ReasonRateLimited        = "rate_limited"
	ReasonTimeout            = "timeout"
	ReasonBusy               = "busy"
	ReasonSourceNotFound     = "source_not_found"
	ReasonNotEnoughProviders = "not_enough_providers"
	ReasonProvidersDisagree  = "providers_disagree"
)

var ErrNoSuchOutput = errors.New("no such output")

const (
	sharedDetailedCheckTimeout  = 8 * time.Second
	chainBoundCheckTimeout      = 9 * time.Second
	checkWithoutDeadlineTimeout = 30 * time.Second
)

// CheckWithoutDeadlineTimeout is checkWithoutDeadlineTimeout, the limit a
// strict check had in v3.10.2, for a caller that must keep a check that short.
const CheckWithoutDeadlineTimeout = checkWithoutDeadlineTimeout

var resolveWithoutDeadlineTimeout = checkWithoutDeadlineTimeout

// Verifier returns the input index that spends outpoint after validating the
// candidate transaction and executing its script.
type Verifier func(ctx context.Context, outpoint, spendingTxid string) (int, error)

type SourceStatus string

const (
	SourceMempool SourceStatus = "mempool"
	SourceMined   SourceStatus = "mined"
)

// SourceChecker fetches and hash-checks a source transaction and reports its
// accepted network state. An error or another state cannot prove unspent.
type SourceChecker func(context.Context, string) (*transaction.Transaction, SourceStatus, error)

type SpentBy struct {
	TxID      string
	Vin       int
	Confirmed bool
}

type DetailedResult struct {
	Status            string
	SpentBy           *SpentBy
	Source            SourceStatus
	ProvidersAgreeing int
	Reason            string
	CheckedAt         time.Time
	Cached            bool
	Chain             *ChainObservation
}

// ChainObservation brackets one detailed provider walk. At retains its
// monotonic clock reading and precedes the End read.
type ChainObservation struct {
	Start, End headers.TipRef
	At         time.Time
}

// Check retains the watcher contract used by certificate and version tracking.
// A cache hit is returned only if ctx is still live after waiting for the lock.
func (w *Watcher) Check(ctx context.Context, outpoint string) (spent bool, spendingTxid string, err error) {
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	key, txid, vout, ok := normalize(outpoint)
	if !ok {
		return false, "", errors.New("invalid outpoint")
	}
	if c, hit, err := w.cached(ctx, key); err != nil {
		return false, "", err
	} else if hit {
		return c.ans.spent, c.ans.txid, nil
	}
	ans, err := w.resolve(ctx, outpoint, txid, vout, 1)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return false, "", err
	}
	ans.checkedAt = time.Now().UTC()
	w.remember(key, ans)
	return ans.spent, ans.txid, nil
}

// CheckDetailed resolves the public spent-status contract. Concurrent checks
// for one outpoint share the same source verification and provider walk.
// Each caller can leave when its context ends. An optional WalkSlots permit
// belongs to the shared walk until its dependencies have returned.
// With Chain or WalkSlots set, callers without a deadline get the walk's
// timeout duration as their wait limit.
func (w *Watcher) CheckDetailed(ctx context.Context, outpoint string) (DetailedResult, error) {
	key, txid, vout, ok := normalize(outpoint)
	if !ok {
		return DetailedResult{}, errors.New("invalid outpoint")
	}
	if c, hit, err := w.cached(ctx, key); err != nil {
		return unknownResult(ReasonTimeout), nil
	} else if hit && detailedCacheHit(c) {
		return detailedAnswer(c.ans, true), nil
	}

	return w.detailedWalk(ctx, flightKey(ctx, key), func(sharedCtx context.Context) (DetailedResult, error) {
		if c, hit, err := w.cached(sharedCtx, key); err != nil {
			return DetailedResult{}, err
		} else if hit && detailedCacheHit(c) {
			return detailedAnswer(c.ans, true), nil
		}
		return w.checkDetailed(sharedCtx, key, txid, vout)
	})
}

// CheckDetailedFresh is CheckDetailed without the answer cache: it always
// walks the providers, so its answer is no older than the call. Concurrent
// fresh checks for one outpoint share one walk; a fresh check never joins a
// CheckDetailed walk, which may answer from the cache. Its answer is cached
// for CheckDetailed like any other.
func (w *Watcher) CheckDetailedFresh(ctx context.Context, outpoint string) (DetailedResult, error) {
	key, txid, vout, ok := normalize(outpoint)
	if !ok {
		return DetailedResult{}, errors.New("invalid outpoint")
	}
	if err := ctx.Err(); err != nil {
		return unknownResult(ReasonTimeout), nil
	}
	return w.detailedWalk(ctx, "fresh:"+flightKey(ctx, key), func(sharedCtx context.Context) (DetailedResult, error) {
		return w.checkDetailed(sharedCtx, key, txid, vout)
	})
}

type detailedFlights struct {
	flight  singleflight.Group
	slotted flightgroup.Group[string, singleflight.Result]
}

func (w *Watcher) detailedWalk(ctx context.Context, key string, walk func(context.Context) (DetailedResult, error)) (DetailedResult, error) {
	if w.walkSlots == nil {
		result := w.startDetailedWalk(ctx, key, walk)
		return w.awaitDetailed(ctx, result)
	}

	base := logquiet.Detached(ctx)
	f := w.slotted.Start(key, 0, 0, func() singleflight.Result {
		select {
		case w.walkSlots <- struct{}{}:
		default:
			return singleflight.Result{Val: unknownResult(ReasonBusy)}
		}
		defer func() { <-w.walkSlots }()
		var pending walkCacheWork
		defer pending.Wait()
		sharedCtx, cancel := w.detailedWalkContext(context.WithValue(base, walkCacheWorkKey{}, &pending))
		defer cancel()
		var result singleflight.Result
		result.Val, result.Err = walk(sharedCtx)
		return result
	})
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, w.detailedTimeout())
		defer cancel()
	}
	r, ok := f.Wait(ctx)
	if !ok {
		return unknownResult(ReasonTimeout), nil
	}
	got, err := detailedFlightResult(r)
	got.Chain = copyObservation(got.Chain)
	return got, err
}

func (w *Watcher) startDetailedWalk(ctx context.Context, key string, walk func(context.Context) (DetailedResult, error)) <-chan singleflight.Result {
	return w.flight.DoChan(key, func() (interface{}, error) {
		// The walk outlives individual callers and keeps their log-quiet mark.
		base := logquiet.Detached(ctx)
		sharedCtx, cancel := w.detailedWalkContext(base)
		defer cancel()
		return walk(sharedCtx)
	})
}

func (w *Watcher) detailedWalkContext(base context.Context) (context.Context, context.CancelFunc) {
	if w.chain != nil || w.walkSlots != nil {
		base = context.WithValue(base, walkCompletionKey{}, true)
	}
	return context.WithTimeout(base, w.detailedTimeout())
}

func (w *Watcher) detailedTimeout() time.Duration {
	if w.chain != nil {
		return chainBoundCheckTimeout
	}
	return sharedDetailedCheckTimeout
}

// flightKey is the singleflight key for outpoint key: log-quiet callers
// share walks only with each other.
func flightKey(ctx context.Context, key string) string {
	if logquiet.Quiet(ctx) {
		return "quiet:" + key
	}
	return key
}

func (w *Watcher) awaitDetailed(ctx context.Context, result <-chan singleflight.Result) (DetailedResult, error) {
	bounded := w.chain != nil || w.walkSlots != nil
	if bounded {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, w.detailedTimeout())
			defer cancel()
		}
	}
	select {
	case <-ctx.Done():
		return unknownResult(ReasonTimeout), nil
	case r := <-result:
		got, err := detailedFlightResult(r)
		if bounded {
			if ctx.Err() != nil {
				return unknownResult(ReasonTimeout), nil
			}
			got.Chain = copyObservation(got.Chain)
		}
		return got, err
	}
}

func detailedFlightResult(r singleflight.Result) (DetailedResult, error) {
	if r.Err != nil {
		if errors.Is(r.Err, ErrNoSuchOutput) {
			return DetailedResult{}, ErrNoSuchOutput
		}
		return unknownFromError(r.Err), nil
	}
	return r.Val.(DetailedResult), nil
}

func (w *Watcher) checkDetailed(ctx context.Context, key, txid string, vout uint32) (DetailedResult, error) {
	if w.source == nil {
		return unknownResult(ReasonSourceNotFound), nil
	}
	var start headers.TipRef
	var startErr error
	if w.chain != nil {
		start, startErr = w.chain()
		if err := ctx.Err(); err != nil {
			return DetailedResult{}, err
		}
	}
	sourceTx, sourceStatus, err := w.source(ctx, txid)
	if w.chain != nil && ctx.Err() != nil {
		return DetailedResult{}, ctx.Err()
	}
	if err != nil {
		if ctx.Err() != nil {
			return DetailedResult{}, ctx.Err()
		}
		return unknownResult(ReasonSourceNotFound), nil
	}
	if sourceTx == nil || sourceTx.TxID().String() != txid {
		return unknownResult(ReasonSourceNotFound), nil
	}
	if uint64(vout) >= uint64(len(sourceTx.Outputs)) {
		return DetailedResult{}, ErrNoSuchOutput
	}

	ans, err := w.resolve(ctx, key, txid, vout, 2)
	if w.chain != nil {
		at := time.Now()
		end, endErr := w.chain()
		if startErr == nil && endErr == nil {
			ans.chain = &ChainObservation{Start: start, End: end, At: at}
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}
	if err != nil {
		return observedUnknown(unknownFromError(err), ans.chain), nil
	}
	if !ans.spent {
		if ans.agreeing < 2 {
			return observedUnknown(unknownResult(ReasonNotEnoughProviders), ans.chain), nil
		}
		if sourceStatus != SourceMempool && sourceStatus != SourceMined {
			return observedUnknown(unknownResult(ReasonSourceNotFound), ans.chain), nil
		}
		ans.source = sourceStatus
	}
	ans.checkedAt = time.Now().UTC()
	w.remember(key, ans)
	return detailedAnswer(ans, false), nil
}

func (w *Watcher) cached(ctx context.Context, key string) (cached, bool, error) {
	w.mu.Lock()
	c, hit := w.cache[key]
	w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return cached{}, false, err
	}
	return c, hit && (c.expires.IsZero() || time.Now().Before(c.expires)), nil
}

func detailedCacheHit(c cached) bool {
	if c.ans.spent {
		return true
	}
	return c.ans.agreeing >= 2 && (c.ans.source == SourceMempool || c.ans.source == SourceMined)
}

func detailedAnswer(ans answer, cached bool) DetailedResult {
	result := DetailedResult{CheckedAt: ans.checkedAt, Cached: cached, Chain: copyObservation(ans.chain)}
	if ans.spent {
		result.Status = StatusSpent
		result.SpentBy = &SpentBy{TxID: ans.txid, Vin: ans.vin, Confirmed: ans.confirmed}
		return result
	}
	result.Status = StatusUnspent
	result.Source = ans.source
	result.ProvidersAgreeing = ans.agreeing
	return result
}

func copyObservation(observation *ChainObservation) *ChainObservation {
	if observation == nil {
		return nil
	}
	copy := *observation
	return &copy
}

func observedUnknown(result DetailedResult, observation *ChainObservation) DetailedResult {
	result.Chain = observation
	return result
}

func unknownFromError(err error) DetailedResult {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return unknownResult(ReasonTimeout)
	case errors.Is(err, errProvidersDisagree):
		return unknownResult(ReasonProvidersDisagree)
	default:
		return unknownResult(ReasonNotEnoughProviders)
	}
}

func unknownResult(reason string) DetailedResult {
	return DetailedResult{Status: StatusUnknown, Reason: reason, CheckedAt: time.Now().UTC()}
}

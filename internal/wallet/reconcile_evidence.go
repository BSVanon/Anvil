package wallet

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// SpendChecker is the script-verified spend check the reconciler uses for an
// input outpoint ("txid_vout"). *spendwatch.Watcher satisfies it: it answers
// spent only after the spending transaction's script verifies, and unspent
// only when two providers agree and the source transaction is accepted.
type SpendChecker interface {
	CheckDetailed(ctx context.Context, outpoint string) (spendwatch.DetailedResult, error)
}

// freshSpendChecker is a SpendChecker that can check an outpoint past its
// own answer cache. *spendwatch.Watcher is one.
type freshSpendChecker interface {
	CheckDetailedFresh(ctx context.Context, outpoint string) (spendwatch.DetailedResult, error)
}

// errReconcileBudget is a lookup refused because the cycle's budget is spent.
var errReconcileBudget = errors.New("reconcile lookup budget spent")

// Per-key backoff after an evidence fault: a probe, a spend check or a proof
// fetch that failed is not asked again until its hold ends.
const (
	reconcileBackoffBase  = 2 * time.Minute
	reconcileBackoffMax   = 2 * time.Hour
	reconcileBackoffLimit = 4096
)

type reconcileBackoff struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]reconcileHold
}

type reconcileHold struct {
	until    time.Time
	failures int
}

func newReconcileBackoff() *reconcileBackoff {
	return &reconcileBackoff{now: time.Now, entries: make(map[string]reconcileHold)}
}

func (b *reconcileBackoff) held(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	hold, ok := b.entries[key]
	return ok && b.now().Before(hold.until)
}

// fail starts or doubles key's hold. When the table is full of live holds,
// the fault is not held: the evidence still reads as a fault this cycle.
func (b *reconcileBackoff) fail(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	hold, ok := b.entries[key]
	if !ok && len(b.entries) >= reconcileBackoffLimit {
		for k, h := range b.entries {
			if !now.Before(h.until) {
				delete(b.entries, k)
			}
		}
		if len(b.entries) >= reconcileBackoffLimit {
			return
		}
	}
	wait := reconcileBackoffBase << min(hold.failures, 6)
	b.entries[key] = reconcileHold{until: now.Add(min(wait, reconcileBackoffMax)), failures: hold.failures + 1}
}

func (b *reconcileBackoff) clear(key string) {
	b.mu.Lock()
	delete(b.entries, key)
	b.mu.Unlock()
}

// outpointFacts is one spend check's answer, cached for the cycle.
type outpointFacts struct {
	fault     bool
	unspent   bool
	spentBy   string
	confirmed bool
}

// conflictFacts is a conflicting transaction X as its checked proof shows
// it: its depth, and X itself, read from the proof's BEEF (R-L compares it
// with T). A fault leaves both unset.
type conflictFacts struct {
	fault bool
	depth int
	tx    *transaction.Transaction
}

// reconcileEvidence gathers chain evidence for one cycle: it spends the
// cycle's lookup budget, paces lookups, keeps the per-cycle outpoint and
// conflict-depth caches, and honours the per-key backoff. It is used from
// the cycle's goroutine only. faults counts the lookups that gave no usable
// answer (held, budget-refused and cached faults included), and answers the
// usable ones, so a row's error can be traced to an upstream fault.
type reconcileEvidence struct {
	services  *AnvilServices
	spends    SpendChecker
	backoff   *reconcileBackoff
	depth     int
	pace      time.Duration
	remaining int
	used      int
	faults    int
	answers   int
	last      time.Time
	outpoints map[string]outpointFacts
	conflicts map[string]conflictFacts
}

func newReconcileEvidence(services *AnvilServices, spends SpendChecker, backoff *reconcileBackoff, depth, lookups int, pace time.Duration) *reconcileEvidence {
	return &reconcileEvidence{
		services: services, spends: spends, backoff: backoff, depth: depth, pace: pace, remaining: lookups,
		outpoints: make(map[string]outpointFacts), conflicts: make(map[string]conflictFacts),
	}
}

// lookup takes one unit of the budget and waits out the pacing gap.
func (e *reconcileEvidence) lookup(ctx context.Context) error {
	if e.remaining <= 0 {
		return errReconcileBudget
	}
	if e.pace > 0 && !e.last.IsZero() {
		if wait := time.Until(e.last.Add(e.pace)); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	e.remaining--
	e.used++
	e.last = time.Now()
	return nil
}

// outpointCached reports whether a spend check for outpoint costs nothing.
func (e *reconcileEvidence) outpointCached(outpoint string) bool {
	_, ok := e.outpoints[outpoint]
	return ok
}

// probe asks every upstream source about T. When a source names a block,
// the proof is fetched, and it counts only when it checks against local
// headers. A fault (no source, a held key, a spent budget, a panic) is
// reported as fault; otherwise the combined sighting class.
func (e *reconcileEvidence) probe(ctx context.Context, hash *chainhash.Hash, key string) (proof *wdk.MerklePathResult, seen seenClass, fault bool) {
	holdKey := "probe:" + key
	source := e.services.evidenceSource()
	if source == nil || e.backoff.held(holdKey) || e.lookup(ctx) != nil {
		e.faults++
		return nil, seenUnclear, true
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			e.backoff.fail(holdKey)
			e.faults++
			proof, seen, fault = nil, seenUnclear, true
		}
	}()
	answers := source.ProbeTxSources(ctx, key)
	if namesBlock(answers) {
		if e.lookup(ctx) != nil {
			e.faults++
			return nil, seenUnclear, true
		}
		if proof, err := e.services.fetchedPath(ctx, source, hash, key); err == nil {
			e.backoff.clear(holdKey)
			e.answers++
			return proof, seenYes, false
		}
	}
	seen = combineSeen(answers)
	if seen == seenUnclear || seen == seenMinedUnproven {
		e.backoff.fail(holdKey)
		e.faults++
	} else {
		e.backoff.clear(holdKey)
		e.answers++
	}
	return nil, seen, false
}

// spend checks one outpoint, once per cycle.
func (e *reconcileEvidence) spend(ctx context.Context, outpoint string) outpointFacts {
	if facts, ok := e.outpoints[outpoint]; ok {
		return facts
	}
	facts := e.checkSpend(ctx, outpoint)
	e.outpoints[outpoint] = facts
	return facts
}

func (e *reconcileEvidence) checkSpend(ctx context.Context, outpoint string) outpointFacts {
	holdKey := "spend:" + outpoint
	if e.spends == nil || e.backoff.held(holdKey) || e.lookup(ctx) != nil {
		return outpointFacts{fault: true}
	}
	result, err := e.spends.CheckDetailed(ctx, outpoint)
	switch {
	case err != nil:
	case result.Status == spendwatch.StatusUnspent:
		e.backoff.clear(holdKey)
		e.answers++
		return outpointFacts{unspent: true}
	case result.Status == spendwatch.StatusSpent && result.SpentBy != nil && result.SpentBy.TxID != "":
		e.backoff.clear(holdKey)
		e.answers++
		return outpointFacts{spentBy: strings.ToLower(result.SpentBy.TxID), confirmed: result.SpentBy.Confirmed}
	}
	e.backoff.fail(holdKey)
	return outpointFacts{fault: true}
}

// classifyExternal turns an outpoint's spend facts into T's spend class. A
// spend by another transaction X is a conflict only when X's proof checks
// against local headers at least the conflict depth below the local tip.
func (e *reconcileEvidence) classifyExternal(ctx context.Context, outpoint, self string) inputEvidence {
	facts := e.spend(ctx, outpoint)
	switch {
	case facts.fault:
		e.faults++
		return inputEvidence{spend: spendError}
	case facts.unspent:
		return inputEvidence{spend: spendUnspent}
	case facts.spentBy == self:
		return inputEvidence{spend: spendSelf}
	case !facts.confirmed:
		return inputEvidence{spend: spendShallow, competing: facts.spentBy}
	}
	conflict := e.conflictDepth(ctx, facts.spentBy)
	switch {
	case conflict.fault:
		e.faults++
		return inputEvidence{spend: spendError}
	case conflict.depth >= e.depth:
		return inputEvidence{spend: spendConflict, competing: facts.spentBy, depth: conflict.depth}
	default:
		return inputEvidence{spend: spendShallow, competing: facts.spentBy, depth: conflict.depth}
	}
}

// conflictDepth is X's confirmation count from its checked proof: one this
// node holds, otherwise one fetched upstream. Cached for the cycle.
func (e *reconcileEvidence) conflictDepth(ctx context.Context, txid string) conflictFacts {
	if facts, ok := e.conflicts[txid]; ok {
		return facts
	}
	facts := e.provenDepth(ctx, txid)
	e.conflicts[txid] = facts
	return facts
}

func (e *reconcileEvidence) provenDepth(ctx context.Context, txid string) conflictFacts {
	hash, key, err := walletTxID(txid)
	if err != nil {
		return conflictFacts{fault: true}
	}
	proof, tx, err := e.services.storedProof(ctx, hash, key)
	if err != nil {
		return conflictFacts{fault: true}
	}
	if proof == nil {
		holdKey := "proof:" + key
		source := e.services.evidenceSource()
		if source == nil || e.backoff.held(holdKey) || e.lookup(ctx) != nil {
			return conflictFacts{fault: true}
		}
		if proof, tx, err = e.services.fetchedProof(ctx, source, hash, key); err != nil {
			e.backoff.fail(holdKey)
			return conflictFacts{fault: true}
		}
		e.backoff.clear(holdKey)
		e.answers++
	}
	if tx == nil {
		return conflictFacts{fault: true}
	}
	return conflictFacts{depth: e.services.depthAt(proof.BlockHeader.Height), tx: tx}
}

// freshUnspent checks outpoint once more right before a re-post, past the
// cycle's outpoint cache and the checker's own answer cache: true only for a
// fresh verified-unspent answer. It takes one unit of the budget. A checker
// without a fresh check, a spent budget, or any other answer is false: no
// re-post.
func (e *reconcileEvidence) freshUnspent(ctx context.Context, outpoint string) bool {
	fresh, ok := e.spends.(freshSpendChecker)
	if !ok || e.lookup(ctx) != nil {
		return false
	}
	result, err := fresh.CheckDetailedFresh(ctx, outpoint)
	if err != nil || result.Status != spendwatch.StatusUnspent {
		return false
	}
	e.answers++
	return true
}

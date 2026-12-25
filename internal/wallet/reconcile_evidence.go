package wallet

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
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

// outpointFacts is one spend check's answer, cached for the cycle.
type outpointFacts struct {
	fault     bool
	unspent   bool
	spentBy   string
	confirmed bool
}

// conflictFacts is a conflicting transaction X as its checked proof shows
// it: its depth, X itself, read from the proof's BEEF (R-L compares it with
// T), and the block that holds it (pin), named from local headers. A fault
// leaves them unset.
type conflictFacts struct {
	fault bool
	depth int
	tx    *transaction.Transaction
	pin   conflictPin
}

// evidenceSource names one kind of upstream evidence about a row: the probe
// of T (every upstream source, and the proof fetch when one names a block),
// the spend checks of T's input outpoints, and the proofs of conflicting
// transactions. The stuck rule weighs a row's upstream faults per source and
// subject (reconcile_marks.go, reconcile_pass.go).
type evidenceSource uint8

const (
	sourceProbe evidenceSource = 1 << iota
	sourceSpend
	sourceProof
)

// reconcileEvidence gathers chain evidence for one cycle: it spends the
// cycle's lookup budget, paces lookups, keeps the per-cycle outpoint and
// conflict-depth caches, and honours the per-key backoff. It is used from
// the cycle's goroutine only. faults counts the lookups that gave no usable
// answer (held, budget-refused and cached faults included), so a row's
// error can be traced to an upstream fault. row is the lookup subjects that
// gave the row being examined a usable answer or faulted for it (beginRow
// resets it).
type reconcileEvidence struct {
	services  *AnvilServices
	spends    SpendChecker
	backoff   *reconcileBackoff
	depth     int
	pace      time.Duration
	remaining int
	used      int
	faults    int
	row       evidenceMarks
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

// beginRow starts the per-row marks for the next row examined.
func (e *reconcileEvidence) beginRow() { e.row = evidenceMarks{} }

// mark records that the lookup of subject by source faulted for the row
// being examined, or gave it a usable answer. A cached answer counts for
// every row that reads it.
func (e *reconcileEvidence) mark(source evidenceSource, subject string, fault bool) {
	e.row.add(source, subject, fault)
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
		e.mark(sourceProbe, key, true)
		return nil, seenUnclear, true
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			e.backoff.fail(holdKey)
			e.faults++
			e.mark(sourceProbe, key, true)
			proof, seen, fault = nil, seenUnclear, true
		}
	}()
	// The repair may wait out a short WhatsOnChain cool-down: a hold it
	// skipped would leave the row unanswered, and an unanswered row never
	// settles (v3.9.3 Gate C2 O6).
	answers := source.ProbeTxSources(spv.WithCooldownWait(ctx), key)
	if namesBlock(answers) {
		if e.lookup(ctx) != nil {
			e.faults++
			e.mark(sourceProbe, key, true)
			return nil, seenUnclear, true
		}
		if proof, err := e.services.fetchedPath(ctx, source, hash, key); err == nil {
			e.backoff.clear(holdKey)
			e.mark(sourceProbe, key, false)
			return proof, seenYes, false
		}
	}
	seen = combineSeen(answers)
	if seen == seenUnclear || seen == seenMinedUnproven {
		e.backoff.fail(holdKey)
		e.faults++
		e.mark(sourceProbe, key, true)
	} else {
		e.backoff.clear(holdKey)
		e.mark(sourceProbe, key, false)
	}
	return nil, seen, false
}

// spend checks one outpoint, once per cycle. The answer serves every later
// row of the cycle, the backfill's further pages included, so a row can
// settle on a verified conflict where a fresh check of a shared input would
// have faulted; its verdict still rests on that conflict's checked proof and
// block, as the settling rule allows (reconcile_terminal.go): the block is
// checked again right before the row's record is written and right before
// and after each of its output releases. A release the wallet refuses is not
// followed by a check, and a release made before a failed check stays made.
func (e *reconcileEvidence) spend(ctx context.Context, outpoint string) outpointFacts {
	facts, ok := e.outpoints[outpoint]
	if !ok {
		facts = e.checkSpend(ctx, outpoint)
		e.outpoints[outpoint] = facts
	}
	e.mark(sourceSpend, outpoint, facts.fault)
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
		return outpointFacts{unspent: true}
	case result.Status == spendwatch.StatusSpent && result.SpentBy != nil && result.SpentBy.TxID != "":
		e.backoff.clear(holdKey)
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
		conflict := e.unconfirmedConflictDepth(ctx, facts.spentBy)
		if conflict.tx != nil {
			if conflict.depth >= e.depth {
				return inputEvidence{spend: spendConflict, competing: facts.spentBy, depth: conflict.depth}
			}
			return inputEvidence{spend: spendShallow, competing: facts.spentBy, depth: conflict.depth}
		}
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
	facts, ok := e.conflicts[txid]
	if !ok {
		facts = e.provenDepth(ctx, txid)
		e.conflicts[txid] = facts
	}
	e.mark(sourceProof, txid, facts.fault || facts.tx == nil)
	return facts
}

// unconfirmedConflictDepth tries the same checked-proof lookup as conflictDepth
// without letting an unavailable proof turn an unconfirmed spend answer into
// a row fault or retry hold. Only a proven fact is kept for this path, and
// only a proven fact marks the row (as an answer, like conflictDepth's).
func (e *reconcileEvidence) unconfirmedConflictDepth(ctx context.Context, txid string) conflictFacts {
	facts, ok := e.conflicts[txid]
	if !ok {
		facts = e.provenDepthQuiet(ctx, txid)
	}
	if facts.fault || facts.tx == nil {
		return conflictFacts{}
	}
	e.conflicts[txid] = facts
	e.mark(sourceProof, txid, false)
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
	}
	if tx == nil {
		return conflictFacts{fault: true}
	}
	header := proof.BlockHeader
	return conflictFacts{depth: e.services.depthAt(header.Height), tx: tx, pin: conflictPin{hash: header.Hash, height: header.Height}}
}

// provenDepthQuiet is provenDepth for an unconfirmed spend answer. Its failed
// paths deliberately leave no reconciliation evidence: a later confirmed
// answer must still perform the normal fault-accounting lookup.
func (e *reconcileEvidence) provenDepthQuiet(ctx context.Context, txid string) conflictFacts {
	hash, key, err := walletTxID(txid)
	if err != nil {
		return conflictFacts{}
	}
	proof, tx, err := e.services.storedProof(ctx, hash, key)
	if err != nil {
		return conflictFacts{}
	}
	if proof == nil {
		holdKey := "proof:" + key
		source := e.services.evidenceSource()
		if source == nil || e.backoff.held(holdKey) || e.lookup(ctx) != nil {
			return conflictFacts{}
		}
		proof, tx, err = e.services.fetchedProof(ctx, source, hash, key)
		if err != nil {
			return conflictFacts{}
		}
		e.backoff.clear(holdKey)
	}
	if tx == nil {
		return conflictFacts{}
	}
	header := proof.BlockHeader
	return conflictFacts{depth: e.services.depthAt(header.Height), tx: tx, pin: conflictPin{hash: header.Hash, height: header.Height}}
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
	e.mark(sourceSpend, outpoint, false)
	return true
}

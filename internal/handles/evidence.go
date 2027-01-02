package handles

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

type RevocationWatcher interface {
	CheckDetailed(context.Context, string) (spendwatch.DetailedResult, error)
	CheckDetailedFresh(context.Context, string) (spendwatch.DetailedResult, error)
}

type revocationHeaders interface {
	HeaderAtHeightRef(uint32) ([]byte, headers.TipRef, error)
}

type revocationKind uint8

const (
	revocationDrop revocationKind = iota + 1
	revocationUnknown
	revocationDisputed
	revocationUnspent
	revocationTipSpend
	revocationBlockSpend
)

type spendBinding struct {
	Height  uint32         `json:"h"`
	Hash    chainhash.Hash `json:"hash"`
	Spender string         `json:"spender"`
	Vin     int            `json:"vin"`
}

type revChange struct {
	entrySeq   uint64
	evictedKey string
	evictedSeq uint64
}

type revocationFact struct {
	kind      revocationKind
	checkedAt time.Time
	tip       headers.TipRef
	block     spendBinding
	agreeing  int
	fresh     bool
	noStore   bool
	entryRead bool
	revChange
}

type revocationReader struct {
	watcher RevocationWatcher
	spender spendwatch.TransactionWithHeightSource
	headers revocationHeaders
	now     func() time.Time
	work    *resolveWork
	calls   outpointFlights[watchAnswer]
	store   *RevocationStore
}

type watchAnswer struct {
	result        spendwatch.DetailedResult
	missingOutput bool
}

type revocationAttempt struct {
	fact     revocationFact // zero means the answer was unusable
	reason   Reason
	orphaned bool
}

func (r *revocationReader) evidence(ctx context.Context, snap DecisionSnapshot, op transaction.Outpoint, tip headers.TipRef, age time.Duration, fresh bool) (revocationFact, Reason) {
	s := r.store
	if s == nil {
		return r.acquire(ctx, op, tip, age, fresh)
	}
	if s.cold.Load() {
		fact, reason := r.acquire(ctx, op, tip, age, fresh)
		fact.noStore = true
		return fact, reason
	}
	reader, ok := snap.(RevocationSnapshot)
	if !ok {
		return revocationFact{}, readErrorReason(ctx)
	}
	key := op.String()
	entry, err := readRevEntry(reader, s.prefix, key)
	if err != nil {
		return revocationFact{}, readErrorReason(ctx)
	}
	fact, reason := r.useEntry(ctx, op, entry, tip, age, fresh)
	fact.entryRead = true
	if fact.entrySeq == 0 { // No committed write, including a lost CAS. Keep the snapshot version.
		fact.entrySeq = entry.Seq
	}
	fact.noStore = fact.noStore || s.suspect.Load()
	return fact, reason
}

func (r *revocationReader) useEntry(ctx context.Context, op transaction.Outpoint, entry revEntry, tip headers.TipRef, age time.Duration, fresh bool) (revocationFact, Reason) {
	var active *spendBinding
	sameChain := true
	for _, binding := range entry.Bindings {
		header, err := readRevocationHeader(r.headers, binding.Height, tip)
		if err != nil {
			return revocationFact{}, readErrorReason(ctx)
		}
		if header == nil {
			sameChain = false
		} else if active == nil && header.BlockHash() == binding.Hash {
			active = &binding
		}
	}
	if active != nil {
		return revocationFact{kind: revocationBlockSpend, block: *active, checkedAt: r.now()}, ""
	}
	if !sameChain {
		// A header read straddled a chain change. The gate fences S0.
		return r.acquire(ctx, op, tip, age, fresh)
	}
	if entry.Dispute != nil && entry.Dispute.Hash == tip.Hash {
		return revocationFact{kind: revocationDisputed, tip: tip, checkedAt: r.now()}, ""
	}
	if entry.Overflow {
		return r.unknown(tip).fact, ""
	}

	var fact revocationFact
	var reason Reason
	transition := entry.Seq != 0 && entry.Clear == nil
	if transition {
		attempt := r.check(ctx, op.String(), tip, age, true)
		fact, reason = attempt.fact, attempt.reason
		if fact.kind == 0 {
			fact = r.unknown(tip).fact
		}
	} else {
		fact, reason = r.acquire(ctx, op, tip, age, fresh)
	}
	if reason != "" {
		return fact, reason
	}
	next := entry
	switch {
	case fact.kind == revocationBlockSpend:
		next.Bindings = append([]spendBinding{fact.block}, entry.Bindings...)
		if len(next.Bindings) > 4 {
			next.Bindings, next.Overflow = next.Bindings[:4], true
		}
		next.Dispute, next.Clear = nil, nil
	case transition && fact.kind == revocationUnspent:
		mark := &revMark{Height: tip.Height, Hash: tip.Hash}
		if entry.Dispute == nil {
			next.Dispute = mark
			fact.kind = revocationDisputed
		} else {
			next.Dispute, next.Clear = nil, mark
		}
	case transition && fact.kind == revocationUnknown && entry.Dispute != nil:
		fact.kind = revocationDisputed
		return fact, ""
	default:
		return fact, ""
	}
	fact.noStore = r.store.updateStamped(op.String(), next, fact.kind == revocationBlockSpend, tip, r.headers, &fact.revChange) == revNotStored
	return fact, ""
}

// acquire runs inside a decision. Its timeout is owned by the decision, even
// when the watcher has mapped an expired call to unknown.
func (r *revocationReader) acquire(ctx context.Context, op transaction.Outpoint, tip headers.TipRef, age time.Duration, fresh bool) (revocationFact, Reason) {
	key := op.String()
	var first revocationAttempt
	if !fresh {
		first = r.check(ctx, key, tip, age, false)
		if first.fact.kind != 0 || first.reason != "" {
			return first.fact, first.reason
		}
	}
	last := r.check(ctx, key, tip, age, true)
	switch {
	case last.reason != "":
		return revocationFact{}, last.reason
	case last.fact.kind == 0:
		return revocationFact{kind: revocationUnknown, tip: tip, checkedAt: r.now()}, ""
	case first.orphaned && last.fact.kind == revocationUnspent:
		last.fact.kind = revocationDisputed
	}
	return last.fact, ""
}

func (r *revocationReader) check(ctx context.Context, key string, tip headers.TipRef, age time.Duration, fresh bool) revocationAttempt {
	if ctx.Err() != nil {
		return revocationAttempt{reason: ReasonTimeout}
	}
	ctx = provenance.WithRequester(logquiet.With(ctx), provenance.RequesterPublic)
	check := r.watcher.CheckDetailed
	if fresh {
		check = r.watcher.CheckDetailedFresh
	}
	// The watch owns its WalkSlots admission. Keep the outpoint flight alive
	// through that call independently of the decisions waiting for it.
	flight := r.calls.start(key, fresh, func() watchAnswer {
		watchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), childCallTimeout)
		defer cancel()
		result, err := check(watchCtx, key)
		if err != nil {
			return watchAnswer{missingOutput: errors.Is(err, spendwatch.ErrNoSuchOutput)}
		}
		return watchAnswer{result: result}
	})
	answer, ok := flight.Wait(ctx)
	if !ok {
		if ctx.Err() != nil {
			return revocationAttempt{reason: ReasonTimeout}
		}
		return r.unknown(tip)
	}
	if answer.missingOutput {
		return revocationAttempt{fact: revocationFact{kind: revocationDrop, checkedAt: r.now()}}
	}

	result := answer.result
	switch result.Status {
	case spendwatch.StatusUnspent:
		if result.ProvidersAgreeing >= 2 {
			return tipAttempt(result, revocationUnspent, tip, r.now(), age)
		}
	case spendwatch.StatusSpent:
		if result.SpentBy != nil {
			return r.spent(ctx, result, tip, age)
		}
		return revocationAttempt{}
	}
	return r.unknown(tip)
}

func (r *revocationReader) unknown(tip headers.TipRef) revocationAttempt {
	return revocationAttempt{fact: revocationFact{kind: revocationUnknown, tip: tip, checkedAt: r.now()}}
}

func tipAttempt(result spendwatch.DetailedResult, kind revocationKind, tip headers.TipRef, now time.Time, age time.Duration) revocationAttempt {
	obs := result.Chain
	if obs == nil || obs.Start != tip || obs.End != tip || !withinRevocationAge(obs.At, now, age) {
		return revocationAttempt{}
	}
	return revocationAttempt{fact: revocationFact{
		kind: kind, tip: tip, checkedAt: obs.At, agreeing: result.ProvidersAgreeing, fresh: !result.Cached,
	}}
}

func withinRevocationAge(checkedAt, now time.Time, age time.Duration) bool {
	return !checkedAt.IsZero() && !checkedAt.After(now) && now.Sub(checkedAt) <= age
}

func (r *revocationReader) spent(ctx context.Context, result spendwatch.DetailedResult, tip headers.TipRef, age time.Duration) revocationAttempt {
	spent := result.SpentBy
	type lookup struct {
		tx     *transaction.Transaction
		height uint32
	}
	spender, ok := runChild(ctx, r.work.children, func(ctx context.Context) lookup {
		tx, height, err := r.spender.TransactionWithHeight(ctx, spent.TxID)
		if err != nil {
			return lookup{}
		}
		return lookup{tx, height}
	})
	if ctx.Err() != nil {
		return revocationAttempt{reason: ReasonTimeout}
	}
	if !ok {
		return r.unknown(tip)
	}
	if spender.tx == nil || spender.tx.TxID().String() != spent.TxID {
		// A regular cached spend can name a transaction for which the current
		// tracking source can no longer establish a mined height.
		return revocationAttempt{}
	}
	if spender.height == spendwatch.UnminedTransactionHeight {
		return tipAttempt(result, revocationTipSpend, tip, r.now(), age)
	}
	return r.blockSpend(ctx, spender.tx, spender.height, spent, result.Cached, tip)
}

func (r *revocationReader) blockSpend(ctx context.Context, tx *transaction.Transaction, height uint32, spent *spendwatch.SpentBy, cached bool, tip headers.TipRef) revocationAttempt {
	if tx.MerklePath == nil || tx.MerklePath.BlockHeight != height {
		return revocationAttempt{}
	}
	root, err := tx.MerklePath.ComputeRoot(tx.TxID())
	if err != nil {
		return revocationAttempt{}
	}
	header, err := readRevocationHeader(r.headers, height, tip)
	if err != nil {
		return revocationAttempt{reason: readErrorReason(ctx)}
	}
	if header == nil {
		return revocationAttempt{}
	}
	if chainhash.Hash(*root) != header.MerkleRoot {
		// The fresh source supplied a proven path, but that path is not on S0.
		return revocationAttempt{orphaned: true}
	}
	return revocationAttempt{fact: revocationFact{
		kind: revocationBlockSpend, checkedAt: r.now(), fresh: !cached,
		block: spendBinding{height, header.BlockHash(), spent.TxID, spent.Vin},
	}}
}

func readRevocationHeader(chain revocationHeaders, height uint32, tip headers.TipRef) (*wire.BlockHeader, error) {
	raw, ref, err := chain.HeaderAtHeightRef(height)
	if err != nil || ref != tip {
		return nil, err
	}
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return &header, nil
}

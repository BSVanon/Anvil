package handles

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/stretchr/testify/require"
)

type scriptedWatchAnswer struct {
	result spendwatch.DetailedResult
	err    error
}

type evidenceWatcher struct {
	t       *testing.T
	regular scriptedWatchAnswer
	fresh   scriptedWatchAnswer
	calls   []bool
	onCheck func()
}

func (w *evidenceWatcher) check(fresh bool) (spendwatch.DetailedResult, error) {
	w.calls = append(w.calls, fresh)
	if w.onCheck != nil {
		w.onCheck()
	}
	if len(w.calls) > 2 {
		w.t.Error("watcher exceeded the row call budget")
	}
	if fresh {
		return w.fresh.result, w.fresh.err
	}
	return w.regular.result, w.regular.err
}

func (w *evidenceWatcher) CheckDetailed(context.Context, string) (spendwatch.DetailedResult, error) {
	return w.check(false)
}

func (w *evidenceWatcher) CheckDetailedFresh(context.Context, string) (spendwatch.DetailedResult, error) {
	return w.check(true)
}

type evidenceLookup func(context.Context, string) (*transaction.Transaction, uint32, error)

func (f evidenceLookup) TransactionWithHeight(ctx context.Context, id string) (*transaction.Transaction, uint32, error) {
	return f(ctx, id)
}

type evidenceHeader func(uint32) ([]byte, headers.TipRef, error)

func (f evidenceHeader) HeaderAtHeightRef(h uint32) ([]byte, headers.TipRef, error) {
	return f(h)
}

type evidenceFixture struct {
	reader *revocationReader
	watch  *evidenceWatcher
	tip    headers.TipRef
	now    time.Time
	tx     *transaction.Transaction
	header wire.BlockHeader
}

func newEvidenceFixture(t *testing.T) *evidenceFixture {
	f := &evidenceFixture{
		tip: headers.TipRef{Height: 40, Gen: headers.Generation{Boot: 1}},
		now: time.Now(), tx: transaction.NewTransaction(), watch: &evidenceWatcher{t: t},
	}
	f.tx.MerklePath = &transaction.MerklePath{
		BlockHeight: 30, Path: [][]*transaction.PathElement{{{Hash: f.tx.TxID()}}},
	}
	f.header.MerkleRoot = chainhash.Hash(*f.tx.TxID())
	f.reader = &revocationReader{
		watcher: f.watch, work: newResolveWork(), now: func() time.Time { return f.now },
		spender: evidenceLookup(func(context.Context, string) (*transaction.Transaction, uint32, error) {
			return f.tx, f.tx.MerklePath.BlockHeight, nil
		}),
		headers: evidenceHeader(func(h uint32) ([]byte, headers.TipRef, error) {
			require.Equal(t, f.tx.MerklePath.BlockHeight, h)
			var buf bytes.Buffer
			require.NoError(t, f.header.Serialize(&buf))
			return buf.Bytes(), f.tip, nil
		}),
	}
	return f
}

func (f *evidenceFixture) unspent() scriptedWatchAnswer {
	// CheckedAt is separate from the observation used for age and branch.
	return scriptedWatchAnswer{result: spendwatch.DetailedResult{
		Status: spendwatch.StatusUnspent, ProvidersAgreeing: 2, CheckedAt: f.now,
		Chain: &spendwatch.ChainObservation{Start: f.tip, End: f.tip, At: f.now.Add(-time.Second)},
	}}
}

func (f *evidenceFixture) spent() scriptedWatchAnswer {
	answer := f.unspent()
	answer.result.Status = spendwatch.StatusSpent
	answer.result.SpentBy = &spendwatch.SpentBy{TxID: f.tx.TxID().String(), Vin: 2, Confirmed: true}
	return answer
}

func (f *evidenceFixture) acquire(t *testing.T, fresh bool) (revocationFact, Reason) {
	t.Helper()
	return f.reader.acquire(t.Context(), transaction.Outpoint{}, f.tip, time.Second, fresh)
}

func TestRevocationB1Usability(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*spendwatch.DetailedResult)
	}{
		{"a_start", func(r *spendwatch.DetailedResult) { r.Chain.Start.Hash[0]++ }},
		{"a_end", func(r *spendwatch.DetailedResult) { r.Chain.End.Hash[0]++ }},
		{"a_equal_hash_new_generation", func(r *spendwatch.DetailedResult) {
			r.Chain.Start.Gen.N++
			r.Chain.End.Gen.N++
		}},
		{"b_absent", func(r *spendwatch.DetailedResult) { r.Chain = nil }},
		{"c_future", func(r *spendwatch.DetailedResult) { r.Chain.At = r.CheckedAt.Add(time.Nanosecond) }},
		{"old", func(r *spendwatch.DetailedResult) { r.Chain.At = r.Chain.At.Add(-time.Nanosecond) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			f.watch.regular, f.watch.fresh = f.unspent(), f.unspent()
			tc.change(&f.watch.regular.result)
			fact, reason := f.acquire(t, false)
			require.Empty(t, reason)
			require.Equal(t, []bool{false, true}, f.watch.calls)
			want := f.watch.fresh.result.Chain.At
			require.Equal(t, revocationFact{kind: revocationUnspent, checkedAt: want, tip: f.tip, agreeing: 2, fresh: true}, fact)
		})
	}

	t.Run("d_block_proven_with_unequal_observation", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.watch.regular = f.spent()
		f.watch.regular.result.Chain.End.Gen.N++
		fact, reason := f.acquire(t, false)
		require.Empty(t, reason)
		require.Equal(t, revocationBlockSpend, fact.kind)
		require.Equal(t, spendBinding{30, f.header.BlockHash(), f.tx.TxID().String(), 2}, fact.block)
		require.Equal(t, f.now, fact.checkedAt)
		require.Equal(t, []bool{false}, f.watch.calls)
	})
	t.Run("e_header_error", func(t *testing.T) {
		f := newEvidenceFixture(t)
		f.watch.regular = f.spent()
		f.reader.headers = evidenceHeader(func(uint32) ([]byte, headers.TipRef, error) {
			return nil, headers.TipRef{}, errors.New("header read failed")
		})
		_, reason := f.acquire(t, false)
		require.Equal(t, ReasonStoreError, reason)
		require.Equal(t, []bool{false}, f.watch.calls)
	})
}

func TestRevocationB1CancellationDuringHeaderRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"read_fault", errors.New("header read failed")},
		{"decode_fault", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			f.watch.regular = f.spent()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.reader.headers = evidenceHeader(func(uint32) ([]byte, headers.TipRef, error) {
				cancel()
				return nil, f.tip, tc.err
			})
			fact, reason := f.reader.acquire(ctx, transaction.Outpoint{}, f.tip, time.Second, false)
			require.Equal(t, ReasonTimeout, reason)
			require.Empty(t, fact)
			require.Equal(t, []bool{false}, f.watch.calls)
		})
	}
}

func TestRevocationB1RetryAndDispute(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   string
		recover bool
		want    revocationKind
	}{
		{"f_lookup_error_recovers", "lookup", true, revocationUnspent},
		{"f_lookup_error_final", "lookup", false, revocationUnknown},
		{"g_path_mismatch_recovers", "path", true, revocationBlockSpend},
		{"g_path_mismatch_final", "path", false, revocationUnknown},
		{"g_block_root_mismatch_final", "orphan", false, revocationUnknown},
		{"g_orphan_then_unspent_disputes", "orphan", true, revocationDisputed},
		{"header_on_different_tip", "ref", true, revocationUnspent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			f.watch.regular, f.watch.fresh = f.spent(), f.spent()
			if tc.recover && tc.cause != "path" {
				f.watch.fresh = f.unspent()
			}
			lookups := 0
			f.reader.spender = evidenceLookup(func(context.Context, string) (*transaction.Transaction, uint32, error) {
				lookups++
				switch tc.cause {
				case "lookup":
					return nil, 0, errors.New("spender lookup failed")
				case "path":
					if lookups == 1 || !tc.recover {
						bad := *f.tx
						bad.MerklePath = &transaction.MerklePath{BlockHeight: 30}
						return &bad, 30, nil
					}
				}
				return f.tx, 30, nil
			})
			switch tc.cause {
			case "orphan":
				f.header.MerkleRoot[0]++
			case "ref":
				header := f.reader.headers
				f.reader.headers = evidenceHeader(func(h uint32) ([]byte, headers.TipRef, error) {
					raw, ref, err := header.HeaderAtHeightRef(h)
					ref.Gen.N++
					return raw, ref, err
				})
			}
			fact, reason := f.acquire(t, false)
			require.Empty(t, reason)
			require.Equal(t, tc.want, fact.kind)
			require.Equal(t, []bool{false, true}, f.watch.calls)
			wantLookups := 1
			if f.watch.fresh.result.SpentBy != nil {
				wantLookups++
			}
			require.Equal(t, wantLookups, lookups)
			if tc.want == revocationDisputed {
				require.Equal(t, f.tip, fact.tip)
				require.Equal(t, f.watch.fresh.result.Chain.At, fact.checkedAt)
			}
		})
	}
}

func TestRevocationB1RT22(t *testing.T) {
	f := newEvidenceFixture(t)
	f.watch.regular = f.spent()
	f.watch.regular.result.Cached = true
	f.tip.Gen.N++ // Cached confirmed on X, acquiring evidence on Y.
	f.watch.fresh = scriptedWatchAnswer{result: spendwatch.DetailedResult{Status: spendwatch.StatusUnknown}}
	f.reader.spender = evidenceLookup(func(context.Context, string) (*transaction.Transaction, uint32, error) {
		return nil, 0, errors.New("status mined but old proof no longer verifies")
	})
	fact, reason := f.acquire(t, false)
	require.Empty(t, reason)
	require.Equal(t, revocationUnknown, fact.kind)
	require.Equal(t, f.tip, fact.tip)
	require.Equal(t, []bool{false, true}, f.watch.calls)
}

func TestRevocationB2WalkBound(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(map[bool]string{false: "regular", true: "fresh"}[fresh], func(t *testing.T) {
			f := newEvidenceFixture(t)
			f.watch.regular, f.watch.fresh = f.spent(), f.spent()
			f.watch.regular.result.Chain = nil
			f.reader.work.children = make(childSlots, 1)
			f.watch.onCheck = func() {
				if !tryTake(f.reader.work.children) {
					t.Error("watcher called inside a child slot")
					return
				}
				<-f.reader.work.children
			}
			lookups := 0
			f.reader.spender = evidenceLookup(func(_ context.Context, id string) (*transaction.Transaction, uint32, error) {
				lookups++
				if len(f.reader.work.children) != 1 || id != f.tx.TxID().String() {
					t.Error("spender lookup missing its slot or spender ID")
				}
				return f.tx, spendwatch.UnminedTransactionHeight, nil
			})
			fact, reason := f.acquire(t, fresh)
			require.Empty(t, reason)
			require.Equal(t, revocationTipSpend, fact.kind)
			require.Equal(t, f.tip, fact.tip)
			require.Equal(t, f.watch.fresh.result.Chain.At, fact.checkedAt)
			want := []bool{false, true}
			if fresh {
				want = []bool{true}
			}
			require.Equal(t, want, f.watch.calls)
			require.Len(t, f.reader.work.children, 0)
			require.Equal(t, len(want), lookups)
		})
	}
}

func TestRevocationB2FinalAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer scriptedWatchAnswer
		want   revocationKind
	}{
		{"missing_output", scriptedWatchAnswer{err: spendwatch.ErrNoSuchOutput}, revocationDrop},
		{"unknown", scriptedWatchAnswer{result: spendwatch.DetailedResult{Status: spendwatch.StatusUnknown}}, revocationUnknown},
		{"one_provider", scriptedWatchAnswer{result: spendwatch.DetailedResult{Status: spendwatch.StatusUnspent, ProvidersAgreeing: 1}}, revocationUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			f.watch.regular = tc.answer
			fact, reason := f.acquire(t, false)
			require.Empty(t, reason)
			require.Equal(t, tc.want, fact.kind)
			require.Equal(t, []bool{false}, f.watch.calls)
		})
	}
}

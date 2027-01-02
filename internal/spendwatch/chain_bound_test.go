package spendwatch

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestF4ChainObservation(t *testing.T) {
	source, spend, _ := detailedTransactions()
	txid := source.TxID().String()
	for _, failure := range []string{"none", "start", "end"} {
		t.Run(failure, func(t *testing.T) {
			start, end := headers.TipRef{Height: 10}, headers.TipRef{Height: 11}
			var sourceAt, resolvedAt, startAt, endAt time.Time
			var reads int
			var providerCalls atomic.Int64
			entered, release := make(chan struct{}), make(chan struct{})
			w := New(Config{
				Providers: detailedProviders(t, txid, map[string]stubAnswer{
					txsource.WhatsOnChain: answerSpentBy(spend.TxID().String()),
				}, &providerCalls, txsource.WhatsOnChain),
				Chain: func() (headers.TipRef, error) {
					reads++
					ref, phase := end, "end"
					if reads == 1 {
						startAt = time.Now()
						ref, phase = start, "start"
					} else {
						endAt = time.Now()
					}
					if failure == phase {
						return headers.TipRef{}, errors.New("unavailable")
					}
					return ref, nil
				},
				Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
					sourceAt = time.Now()
					close(entered)
					<-release
					return source, SourceMined, nil
				},
				Verifier: func(context.Context, string, string) (int, error) {
					resolvedAt = time.Now()
					return 0, nil
				},
			})
			results := make(chan DetailedResult, 2)
			check := func(ctx context.Context) {
				got, _ := w.CheckDetailed(ctx, txid+"_0")
				results <- got
			}
			go check(t.Context())
			<-entered
			joined := &waitingContext{Context: t.Context(), waiting: make(chan struct{})}
			go check(joined)
			<-joined.waiting
			close(release)
			first, second := <-results, <-results
			cached, err := w.CheckDetailed(t.Context(), txid+"_0")
			if err != nil || first.Status != StatusSpent || second.Status != StatusSpent || cached.Status != StatusSpent ||
				first.Cached || second.Cached || !cached.Cached || reads != 2 || providerCalls.Load() != 1 ||
				startAt.After(sourceAt) || resolvedAt.Before(sourceAt) || endAt.Before(resolvedAt) {
				t.Fatalf("first=%+v second=%+v cached=%+v err=%v reads=%d calls=%d", first, second, cached, err, reads, providerCalls.Load())
			}
			if failure != "none" {
				if first.Chain != nil || second.Chain != nil || cached.Chain != nil {
					t.Fatal("chain read failure left an observation")
				}
				return
			}
			obs := first.Chain
			if obs == nil || obs.Start != start || obs.End != end || obs.At == obs.At.Round(0) ||
				obs.At.Before(resolvedAt) || obs.At.After(endAt) || second.Chain == nil || cached.Chain == nil ||
				*second.Chain != *obs || *cached.Chain != *obs || second.Chain == obs || cached.Chain == obs {
				t.Fatalf("leader=%+v joined=%+v cached=%+v", obs, second.Chain, cached.Chain)
			}
		})
	}
}

type f4HeightSource func(context.Context, string) (*transaction.Transaction, uint32, error)

func (s f4HeightSource) TransactionWithHeight(ctx context.Context, txid string) (*transaction.Transaction, uint32, error) {
	return s(ctx, txid)
}

func (s f4HeightSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	tx, _, err := s(ctx, txid)
	return tx, err
}

func TestF4ChainBoundSources(t *testing.T) {
	source, _, _ := detailedTransactions()
	txid := source.TxID().String()
	var calls uint32
	bound := ChainBoundSource(f4HeightSource(func(context.Context, string) (*transaction.Transaction, uint32, error) {
		calls++
		return source, calls, nil
	}))
	ctx := t.Context()
	walk := bound.forVerification()
	for want := uint32(1); want <= 2; want++ {
		tx, err := walk.Tx(ctx, txid)
		height, heightErr := walk.TransactionHeight(ctx, txid, tx)
		if err != nil || heightErr != nil || height != want || calls != want {
			t.Fatalf("Tx or height = %d, %v, %v, calls=%d", height, err, heightErr, calls)
		}
	}
	clone := *source
	if _, err := walk.TransactionHeight(ctx, txid, &clone); err == nil {
		t.Fatal("height returned for a different pointer")
	}
	if _, err := walk.TransactionHeight(ctx, "wrong", source); err == nil {
		t.Fatal("height returned for a different txid")
	}
	if _, err := bound.forVerification().TransactionHeight(ctx, txid, source); err == nil {
		t.Fatal("height escaped its call")
	}
	for _, tc := range []struct {
		height uint32
		status SourceStatus
		err    error
	}{
		{10, SourceMined, nil}, {UnminedTransactionHeight, SourceMempool, nil},
		{10, "", errors.New("no node proof")}, {UnminedTransactionHeight, "", errors.New("unmined status unknown")},
	} {
		check := ChainBoundCheckSource(f4HeightSource(func(context.Context, string) (*transaction.Transaction, uint32, error) {
			return source, tc.height, tc.err
		}))
		got, status, err := check(ctx, txid)
		if status != tc.status || !errors.Is(err, tc.err) || (got == source) != (tc.err == nil) {
			t.Fatalf("height=%d status=%s tx=%p err=%v", tc.height, status, got, err)
		}
	}
}

func TestF4CachedForkSpend(t *testing.T) {
	source, spend, transactions := detailedTransactions()
	txid, spender := source.TxID().String(), spend.TxID().String()
	var forked, forkOnProvider atomic.Bool
	var missing, claims atomic.Int64
	fresh := f4HeightSource(func(ctx context.Context, id string) (*transaction.Transaction, uint32, error) {
		if forked.Load() && id == txid {
			missing.Add(1)
			return nil, 0, errors.New("source absent on branch Y")
		}
		tx, err := transactions.Tx(ctx, id)
		return tx, 900_000, err
	})
	cache := NewCachedTransactionSource(fresh)
	for _, id := range []string{txid, spender} {
		tx, err := cache.Tx(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cache.TransactionHeight(t.Context(), id, tx); err != nil {
			t.Fatal(err)
		}
	}
	checker := func(ctx context.Context, id string) (*transaction.Transaction, SourceStatus, error) {
		tx, err := cache.Tx(ctx, id)
		return tx, SourceMined, err
	}
	providers := regressionProviders(t, func(*http.Request) (*http.Response, error) {
		claims.Add(1)
		if forkOnProvider.Load() {
			forked.Store(true)
		}
		code, body := answerSpentBy(spender)(txsource.WhatsOnChain, txid, 0)
		return regressionResponse(code, body), nil
	}, txsource.WhatsOnChain)
	route := New(Config{Providers: providers, Source: checker, Verifier: ScriptVerifier(cache)})
	bound := New(Config{RequestGap: time.Nanosecond, Providers: providers,
		Source: ChainBoundCheckSource(fresh), Verifier: ScriptVerifier(ChainBoundSource(fresh)),
		Chain: func() (headers.TipRef, error) {
			if forked.Load() {
				return headers.TipRef{Height: 11}, nil
			}
			return headers.TipRef{Height: 10}, nil
		},
	})
	forked.Store(true)
	check := func(w *Watcher, wantStatus, wantReason string) DetailedResult {
		t.Helper()
		got, err := w.CheckDetailedFresh(t.Context(), txid+"_0")
		if err != nil || got.Status != wantStatus || got.Reason != wantReason {
			t.Fatalf("got %+v, %v; want %s/%s", got, err, wantStatus, wantReason)
		}
		return got
	}
	if got := check(route, StatusSpent, ""); got.Chain != nil || missing.Load() != 0 {
		t.Fatal("nil Chain verifier did not use the existing cached proof")
	}
	check(bound, StatusUnknown, ReasonSourceNotFound)
	forked.Store(false)
	good := check(bound, StatusSpent, "")
	if good.Chain == nil || good.Chain.Start != good.Chain.End {
		t.Fatalf("stable branch observation = %+v", good.Chain)
	}
	forkOnProvider.Store(true)
	got := check(bound, StatusUnknown, ReasonNotEnoughProviders)
	if missing.Load() != 2 || claims.Load() != 3 || got.Chain == nil || got.Chain.Start == got.Chain.End {
		t.Fatalf("missing=%d claims=%d observation=%+v", missing.Load(), claims.Load(), got.Chain)
	}
}

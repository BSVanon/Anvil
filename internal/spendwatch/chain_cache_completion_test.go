package spendwatch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type f4CacheCompletionSource struct {
	resolveTxSource
	spender     string
	blockHeight bool
	block       func(context.Context)
}

func (s f4CacheCompletionSource) Tx(ctx context.Context, id string) (*transaction.Transaction, error) {
	if id == s.spender && !s.blockHeight {
		s.block(ctx)
	}
	return s.resolveTxSource.Tx(ctx, id)
}

func (s f4CacheCompletionSource) TransactionHeight(ctx context.Context, id string, tx *transaction.Transaction) (uint32, error) {
	if id == s.spender && s.blockHeight {
		s.block(ctx)
	}
	return s.resolveTxSource.TransactionHeight(ctx, id, tx)
}

func TestF4B5CacheCompletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fresh       bool
		blockHeight bool
		nilChain    bool
		legacy      bool
	}{
		{name: "detailed"},
		{name: "fresh_adapters", fresh: true},
		{name: "height_flight", blockHeight: true},
		{name: "slots_without_chain", nilChain: true},
		{name: "nil_config", nilChain: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, spend, transactions := detailedTransactions()
			txid, spender := source.TxID().String(), spend.TxID().String()
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			cached := NewCachedTransactionSource(f4CacheCompletionSource{
				resolveTxSource: transactions,
				spender:         spender,
				blockHeight:     tc.blockHeight,
				block: func(ctx context.Context) {
					started <- ctx
					<-release
				},
			})
			var calls atomic.Int64
			cfg := Config{
				Source: minedSource(source, new(atomic.Int64)),
				Providers: detailedProviders(t, txid, map[string]stubAnswer{
					txsource.WhatsOnChain: answerSpentBy(spender),
				}, &calls, txsource.WhatsOnChain),
				Verifier: ScriptVerifier(cached),
			}
			if !tc.legacy {
				cfg.WalkSlots = make(chan struct{}, 1)
			}
			if !tc.nilChain {
				cfg.Chain = func() (headers.TipRef, error) { return headers.TipRef{Height: 1}, nil }
			}
			if tc.fresh {
				fresh := f4HeightSource(func(ctx context.Context, id string) (*transaction.Transaction, uint32, error) {
					if id == spender {
						tx, err := cached.Tx(ctx, id)
						return tx, UnminedTransactionHeight, err
					}
					tx, err := transactions.Tx(ctx, id)
					return tx, UnminedTransactionHeight, err
				})
				cfg.Source = ChainBoundCheckSource(fresh)
				cfg.Verifier = ScriptVerifier(ChainBoundSource(fresh))
			}
			walk := make(chan context.Context, 1)
			precheck := cfg.Source
			cfg.Source = func(ctx context.Context, id string) (*transaction.Transaction, SourceStatus, error) {
				select {
				case walk <- ctx:
				default:
				}
				return precheck(ctx, id)
			}
			verified := make(chan struct{})
			verify := cfg.Verifier
			cfg.Verifier = func(ctx context.Context, outpoint, spender string) (int, error) {
				defer close(verified)
				return verify(ctx, outpoint, spender)
			}
			w := New(cfg)
			check := w.CheckDetailed
			if tc.fresh {
				check = w.CheckDetailedFresh
			}
			caller, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			finished := startF4Check(caller, check, txid+"_0")
			var inner context.Context
			select {
			case inner = <-started:
			case <-caller.Done():
				t.Fatal("cache dependency did not start before the caller deadline")
			}
			wantF4Unknown(t, finished, ReasonTimeout)
			if tc.legacy {
				if err := inner.Err(); err != nil {
					t.Fatalf("caller canceled the detached cache fetch: %v", err)
				}
				unblock()
			} else {
				wantF4Unknown(t, startF4Check(t.Context(), check, txid+"_1"), ReasonBusy)
				walkCtx := <-walk
				select {
				case <-walkCtx.Done():
				case <-time.After(12 * time.Second):
					t.Fatal("walk context did not expire")
				}
			}
			select {
			case <-verified:
			case <-time.After(2 * time.Second):
				t.Fatal("verifier did not return when its cache wait ended")
			}
			if !tc.legacy {
				wantF4SlotsHeld(t, cfg.WalkSlots)
				unblock()
				waitF4SlotsFreed(t, cfg.WalkSlots)
			}
		})
	}
}

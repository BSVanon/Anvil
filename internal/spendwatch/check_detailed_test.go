package spendwatch

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func detailedProviders(t *testing.T, txid string, answers map[string]stubAnswer, calls *atomic.Int64, order ...string) *txsource.Providers {
	t.Helper()
	return regressionProviders(t, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		provider := map[string]string{
			"woc.invalid": txsource.WhatsOnChain, "bb.invalid": txsource.BananaBlocks, "bitails.invalid": txsource.Bitails,
		}[r.URL.Host]
		answer := answers[provider]
		if answer == nil {
			return regressionResponse(http.StatusInternalServerError, `{"error":"unavailable"}`), nil
		}
		code, body := answer(provider, txid, 0)
		return regressionResponse(code, body), nil
	}, order...)
}

func detailedTransactions() (*transaction.Transaction, *transaction.Transaction, resolveTxSource) {
	source, spend := spendPair(900, script.Script{script.OpTRUE}, script.Script{})
	return source, spend, resolveTxSource{txs: map[string]*transaction.Transaction{
		source.TxID().String(): source, spend.TxID().String(): spend,
	}}
}

func TestCheckDetailedAnswerMatrix(t *testing.T) {
	source, spend, transactions := detailedTransactions()
	txid := source.TxID().String()
	invalidSpender := strings.Repeat("f", 64)
	tests := []struct {
		name      string
		answers   map[string]stubAnswer
		order     []string
		source    SourceChecker
		outpoint  string
		want      string
		reason    string
		wantError error
	}{
		{name: "verified spend", answers: map[string]stubAnswer{txsource.WhatsOnChain: answerSpentBy(spend.TxID().String())}, order: []string{txsource.WhatsOnChain}, want: StatusSpent},
		{name: "failed spend claim", answers: map[string]stubAnswer{txsource.BananaBlocks: answerSpentBy(invalidSpender)}, order: []string{txsource.BananaBlocks}, want: StatusUnknown, reason: ReasonNotEnoughProviders},
		{name: "two agreeing unspents", answers: map[string]stubAnswer{txsource.WhatsOnChain: answerUnspent, txsource.Bitails: answerUnspent}, order: []string{txsource.WhatsOnChain, txsource.Bitails}, want: StatusUnspent},
		{name: "single provider", answers: map[string]stubAnswer{txsource.WhatsOnChain: answerUnspent}, order: []string{txsource.WhatsOnChain}, want: StatusUnknown, reason: ReasonNotEnoughProviders},
		{name: "source not found", answers: map[string]stubAnswer{}, order: []string{txsource.WhatsOnChain}, source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			return nil, "", errors.New("missing")
		}, want: StatusUnknown, reason: ReasonSourceNotFound},
		{name: "source hash mismatch", answers: map[string]stubAnswer{}, order: []string{txsource.WhatsOnChain}, source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			return transaction.NewTransaction(), SourceMined, nil
		}, want: StatusUnknown, reason: ReasonSourceNotFound},
		{name: "source status not accepted", answers: map[string]stubAnswer{txsource.WhatsOnChain: answerUnspent, txsource.Bitails: answerUnspent}, order: []string{txsource.WhatsOnChain, txsource.Bitails}, source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			return source, "", nil
		}, want: StatusUnknown, reason: ReasonSourceNotFound},
		{name: "vout out of range", answers: map[string]stubAnswer{}, order: []string{txsource.WhatsOnChain}, outpoint: txid + "_1", wantError: ErrNoSuchOutput},
		{name: "providers disagree", answers: map[string]stubAnswer{txsource.WhatsOnChain: answerUnspent, txsource.BananaBlocks: answerSpentBy(invalidSpender)}, order: []string{txsource.WhatsOnChain, txsource.BananaBlocks}, want: StatusUnknown, reason: ReasonProvidersDisagree},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			providers := detailedProviders(t, txid, tt.answers, &calls, tt.order...)
			sourceCheck := tt.source
			if sourceCheck == nil {
				sourceCheck = func(_ context.Context, asked string) (*transaction.Transaction, SourceStatus, error) {
					if asked != txid {
						return nil, "", errors.New("missing")
					}
					return source, SourceMined, nil
				}
			}
			w := New(Config{RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions), Source: sourceCheck})
			outpoint := tt.outpoint
			if outpoint == "" {
				outpoint = txid + "_0"
			}
			got, err := w.CheckDetailed(context.Background(), outpoint)
			if !errors.Is(err, tt.wantError) {
				t.Fatalf("error = %v, want %v", err, tt.wantError)
			}
			if tt.wantError != nil {
				return
			}
			if got.Status != tt.want || got.Reason != tt.reason || got.CheckedAt.IsZero() || got.Cached {
				t.Fatalf("result = %+v, want status=%q reason=%q fresh", got, tt.want, tt.reason)
			}
			switch tt.want {
			case StatusSpent:
				if got.SpentBy == nil || got.SpentBy.TxID != spend.TxID().String() || got.SpentBy.Vin != 0 || !got.SpentBy.Confirmed {
					t.Fatalf("spent_by = %+v", got.SpentBy)
				}
			case StatusUnspent:
				if got.Source != SourceMined || got.ProvidersAgreeing != 2 {
					t.Fatalf("unspent detail = %+v", got)
				}
			}
		})
	}
}

func TestCheckDetailedCoalescesFiftyIdenticalRequests(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	var providerCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent, txsource.Bitails: answerUnspent,
	}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
	var sourceCalls atomic.Int64
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	w := New(Config{
		RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
		Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			sourceCalls.Add(1)
			once.Do(func() { close(entered) })
			<-release
			return source, SourceMempool, nil
		},
	})
	const n = 50
	start := make(chan struct{})
	results := make(chan DetailedResult, n)
	var ready sync.WaitGroup
	ready.Add(n)
	for range n {
		go func() {
			ready.Done()
			<-start
			got, _ := w.CheckDetailed(context.Background(), txid+"_0")
			results <- got
		}()
	}
	ready.Wait()
	close(start)
	<-entered
	close(release)
	for range n {
		if got := <-results; got.Status != StatusUnspent {
			t.Fatalf("coalesced result = %+v", got)
		}
	}
	if sourceCalls.Load() != 1 || providerCalls.Load() != 2 {
		t.Fatalf("source resolves=%d provider calls=%d, want 1 resolve and 2 independent reports", sourceCalls.Load(), providerCalls.Load())
	}
}

type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestCheckDetailedInitiatorCancellationDoesNotCancelJoinedCaller(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	var providerCalls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent, txsource.Bitails: answerUnspent,
	}, &providerCalls, txsource.WhatsOnChain, txsource.Bitails)
	entered := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var sourceCalls atomic.Int64
	w := New(Config{
		RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
		Source: func(ctx context.Context, _ string) (*transaction.Transaction, SourceStatus, error) {
			sourceCalls.Add(1)
			close(entered)
			<-release
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
			return source, SourceMempool, nil
		},
	})
	type checkResult struct {
		result DetailedResult
		err    error
	}
	initiatorCtx, cancelInitiator := context.WithCancel(context.Background())
	initiator := make(chan checkResult, 1)
	go func() {
		got, err := w.CheckDetailed(initiatorCtx, txid+"_0")
		initiator <- checkResult{got, err}
	}()
	<-entered

	joinedCtx := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
	joined := make(chan checkResult, 1)
	go func() {
		got, err := w.CheckDetailed(joinedCtx, txid+"_0")
		joined <- checkResult{got, err}
	}()
	<-joinedCtx.waiting
	cancelInitiator()
	if got := <-initiator; got.err != nil || got.result.Status != StatusUnknown || got.result.Reason != ReasonTimeout {
		t.Fatalf("cancelled initiator = %+v err=%v", got.result, got.err)
	}
	close(release)
	got := <-joined
	if got.err != nil || got.result.Status != StatusUnspent || got.result.Source != SourceMempool {
		t.Fatalf("joined result = %+v err=%v", got.result, got.err)
	}
	if sourceCalls.Load() != 1 || providerCalls.Load() != 2 {
		t.Fatalf("source calls=%d provider calls=%d, want one shared upstream check", sourceCalls.Load(), providerCalls.Load())
	}
}

func TestCheckTreatsAnUnverifiableClaimAsNoProviderAnswer(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	var calls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.BananaBlocks: answerSpentBy(strings.Repeat("f", 64)),
		txsource.Bitails:      answerUnspent,
	}, &calls, txsource.BananaBlocks, txsource.Bitails)
	w := New(Config{RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions)})
	spent, by, err := w.Check(t.Context(), txid+"_0")
	if err != nil || spent || by != "" {
		t.Fatalf("Check = spent %v by %q err %v, want the later unspent answer", spent, by, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want rejected claim skipped and next provider asked", calls.Load())
	}
}

func TestCheckDetailedMarksARepeatedAnswerCached(t *testing.T) {
	source, _, transactions := detailedTransactions()
	txid := source.TxID().String()
	var calls atomic.Int64
	providers := detailedProviders(t, txid, map[string]stubAnswer{
		txsource.WhatsOnChain: answerUnspent, txsource.Bitails: answerUnspent,
	}, &calls, txsource.WhatsOnChain, txsource.Bitails)
	w := New(Config{
		RequestGap: time.Nanosecond, Providers: providers, Verifier: ScriptVerifier(transactions),
		Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			return source, SourceMempool, nil
		},
	})
	first, err := w.CheckDetailed(context.Background(), txid+"_0")
	if err != nil || first.Cached {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	second, err := w.CheckDetailed(context.Background(), txid+"_0")
	if err != nil || !second.Cached || !second.CheckedAt.Equal(first.CheckedAt) || calls.Load() != 2 {
		t.Fatalf("second = %+v err=%v provider calls=%d", second, err, calls.Load())
	}
}

func TestCheckDetailedExpiredDeadlineIsTimeout(t *testing.T) {
	w := New(Config{Source: func(ctx context.Context, _ string) (*transaction.Transaction, SourceStatus, error) {
		<-ctx.Done()
		return nil, "", ctx.Err()
	}})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	start := time.Now()
	got, err := w.CheckDetailed(ctx, fakeOutpoint(700))
	if err != nil || got.Status != StatusUnknown || got.Reason != ReasonTimeout {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expired deadline returned after %v", elapsed)
	}
}

func TestCheckDetailedDoesNotCacheUnknown(t *testing.T) {
	var calls atomic.Int64
	w := New(Config{Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
		calls.Add(1)
		return nil, "", errors.New("missing")
	}})
	for range 2 {
		got, err := w.CheckDetailed(context.Background(), fakeOutpoint(702))
		if err != nil || got.Status != StatusUnknown || got.Reason != ReasonSourceNotFound || got.Cached {
			t.Fatalf("result=%+v err=%v", got, err)
		}
	}
	if calls.Load() != 2 || w.cacheLen() != 0 {
		t.Fatalf("source calls=%d cache entries=%d, want unknown rechecked and uncached", calls.Load(), w.cacheLen())
	}
}

type lockSignalContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (c *lockSignalContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestCheckRechecksContextAfterCacheLock(t *testing.T) {
	w := New(Config{})
	key := fakeOutpoint(701)
	w.remember(key, answer{agreeing: 2})
	base, cancel := context.WithCancel(context.Background())
	ctx := &lockSignalContext{Context: base, checked: make(chan struct{})}
	w.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, _, err := w.Check(ctx, key)
		done <- err
	}()
	<-ctx.checked
	cancel()
	w.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cached check returned %v after cancellation while blocked on cache lock", err)
	}
}

func TestScriptVerifierReturnsMatchingInputIndex(t *testing.T) {
	source, spend, transactions := detailedTransactions()
	other := chainhash.HashH([]byte("other source"))
	spend.Inputs = append([]*transaction.TransactionInput{{
		SourceTXID: &other, SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	}}, spend.Inputs...)
	transactions.txs[spend.TxID().String()] = spend
	vin, err := ScriptVerifier(transactions)(context.Background(), source.TxID().String()+"_0", spend.TxID().String())
	if err != nil || vin != 1 {
		t.Fatalf("vin=%d err=%v, want vin 1", vin, err)
	}
}

func TestDetailedCacheLifetimes(t *testing.T) {
	w := New(Config{UnspentTTL: 17 * time.Second})
	now := time.Now()
	w.remember("unspent", answer{})
	w.remember("unconfirmed", answer{spent: true})
	w.remember("other-confirmed", answer{spent: true, confirmed: true, provider: txsource.BananaBlocks})
	w.remember("woc-confirmed", answer{spent: true, confirmed: true, provider: txsource.WhatsOnChain})
	if got := w.cache["unspent"].expires.Sub(now); got < 16*time.Second || got > 18*time.Second {
		t.Fatalf("unspent TTL = %v", got)
	}
	if got := w.cache["unconfirmed"].expires.Sub(now); got < 59*time.Second || got > 61*time.Second {
		t.Fatalf("unconfirmed spend TTL = %v", got)
	}
	if got := w.cache["other-confirmed"].expires.Sub(now); got < 59*time.Second || got > 61*time.Second {
		t.Fatalf("non-WhatsOnChain confirmed spend TTL = %v", got)
	}
	if !w.cache["woc-confirmed"].expires.IsZero() {
		t.Fatal("WhatsOnChain confirmed spend must remain until bounded-cache eviction")
	}
}

func TestConfiguredUnconfirmedCacheLifetime(t *testing.T) {
	w := New(Config{UnconfirmedTTL: 5 * time.Second})
	now := time.Now()
	w.remember("unconfirmed", answer{spent: true})
	if got := w.cache["unconfirmed"].expires.Sub(now); got < 4*time.Second || got > 6*time.Second {
		t.Fatalf("unconfirmed spend TTL = %v, want 5s", got)
	}
}

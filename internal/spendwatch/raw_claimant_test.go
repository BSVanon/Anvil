package spendwatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type regressionTransport func(*http.Request) (*http.Response, error)

func (f regressionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func regressionResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func regressionProviders(t *testing.T, fn regressionTransport, order ...string) *txsource.Providers {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = fn
	t.Cleanup(func() { http.DefaultTransport = old })
	p, err := txsource.NewProviders(order, txsource.URLOverrides{
		WhatsOnChain: "http://woc.invalid", BananaBlocks: "http://bb.invalid", Bitails: "http://bitails.invalid",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type claimantRawSource struct {
	local map[string]*transaction.Transaction
	p     *txsource.Providers
}

func (s claimantRawSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	if tx := s.local[txid]; tx != nil {
		return tx, nil
	}
	raw, _, err := s.p.FetchRawTx(ctx, txid)
	if err != nil {
		return nil, err
	}
	return transaction.NewTransactionFromBytes(raw)
}

func (claimantRawSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	return UnminedTransactionHeight, nil
}

func claimantFixture(t *testing.T) (*Watcher, string, string, *atomic.Int64) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 0, UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	var claimantRaw atomic.Int64
	p := regressionProviders(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "woc.invalid" && strings.HasSuffix(r.URL.Path, "/spent"):
			return regressionResponse(http.StatusOK, fmt.Sprintf(`{"txid":%q,"vin":0,"status":"confirmed"}`, spend.TxID().String())), nil
		case r.URL.Host == "woc.invalid" && strings.HasSuffix(r.URL.Path, "/hex"):
			claimantRaw.Add(1)
			return regressionResponse(http.StatusOK, spend.Hex()), nil
		case r.URL.Host == "bb.invalid" && strings.HasSuffix(r.URL.Path, "/spend"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			return regressionResponse(http.StatusOK, fmt.Sprintf(`{"spent":false,"txid":%q,"vout":0}`, parts[len(parts)-3])), nil
		case r.URL.Host == "bb.invalid" && strings.HasSuffix(r.URL.Path, "/hex"):
			return regressionResponse(http.StatusNotFound, ""), nil
		default:
			return regressionResponse(http.StatusServiceUnavailable, ""), nil
		}
	}, txsource.WhatsOnChain, txsource.BananaBlocks)
	src := claimantRawSource{local: map[string]*transaction.Transaction{source.TxID().String(): source}, p: p}
	w := New(Config{RequestGap: time.Millisecond, PollInterval: 10 * time.Millisecond, Verifier: ScriptVerifier(src), Providers: p})
	return w, (&transaction.Outpoint{Txid: *source.TxID(), Index: 0}).String(), spend.TxID().String(), &claimantRaw
}

func TestCheckFetchesGenuineSpendFromClaimingProvider(t *testing.T) {
	w, outpoint, spender, rawCalls := claimantFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	spent, by, err := w.Check(ctx, outpoint)
	if err != nil || !spent || by != spender {
		t.Fatalf("spent=%v by=%q err=%v, want genuine spender %s", spent, by, err, spender)
	}
	if rawCalls.Load() != 1 {
		t.Fatalf("claimant raw calls=%d, want 1", rawCalls.Load())
	}
}

func TestPollFetchesGenuineSpendFromClaimingProvider(t *testing.T) {
	w, outpoint, spender, rawCalls := claimantFixture(t)
	got := make(chan string, 1)
	w.OnSpent("test", func(outpoint, spendingTxid string) { got <- outpoint + ">" + spendingTxid })
	if err := w.Watch(outpoint, "test"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	done := make(chan struct{})
	go func() {
		w.Run(ctx)
		close(done)
	}()
	select {
	case event := <-got:
		key, _, _, _ := normalize(outpoint)
		if want := key + ">" + spender; event != want {
			t.Fatalf("event=%q, want %q", event, want)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	<-done
	if rawCalls.Load() != 1 {
		t.Fatalf("claimant raw calls=%d, want 1", rawCalls.Load())
	}
}

func TestScriptVerifierMissingOutputReturnsError(t *testing.T) {
	source := transaction.NewTransaction()
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 1, UnlockingScript: &script.Script{script.Op1}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	txs := exactRegressionSource{source.TxID().String(): source, spend.TxID().String(): spend}
	outpoint := (&transaction.Outpoint{Txid: *source.TxID(), Index: 1}).String()
	_, err := ScriptVerifier(txs)(context.Background(), outpoint, spend.TxID().String())
	if err == nil || !strings.Contains(err.Error(), "revocation output is missing") {
		t.Fatalf("got %v, want missing-output error", err)
	}
}

type exactRegressionSource map[string]*transaction.Transaction

func (s exactRegressionSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx := s[txid]; tx != nil {
		return tx, nil
	}
	return nil, errors.New("missing")
}

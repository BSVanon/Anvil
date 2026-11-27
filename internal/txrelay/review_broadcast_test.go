package txrelay

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestBroadcastWrappersPreserveSanitizedRefusal(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	tx, err := transaction.NewTransactionFromBytes(ef)
	if err != nil {
		t.Fatal(err)
	}
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid", APIKey: "review-secret"}, func(*http.Request) (*http.Response, error) {
		return fixResponse(465, "fee too low: review-secret"), nil
	})
	b := NewBroadcaster(NewMempool(), c, slog.Default())

	results := make([]*BroadcastResult, 0, 2)
	if result, err := b.BroadcastToARCContext(context.Background(), tx.Bytes()); err != nil {
		t.Fatal(err)
	} else {
		results = append(results, result)
	}
	if result, err := b.BroadcastToARCTxContext(context.Background(), tx); err != nil {
		t.Fatal(err)
	} else {
		results = append(results, result)
	}
	for i, result := range results {
		if result.Status != "REJECTED" || result.Accepted {
			t.Fatalf("wrapper %d downgraded refusal: %+v", i, result)
		}
		if strings.Contains(result.Message, "review-secret") || !strings.Contains(result.Message, "[redacted]") {
			t.Fatalf("wrapper %d returned unsanitized cause: %q", i, result.Message)
		}
	}
}

func TestBroadcastContextStopsUpstreamWalk(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	b := NewBroadcaster(NewMempool(), c, slog.Default())
	done := make(chan *BroadcastResult, 1)
	go func() {
		result, _ := b.BroadcastToARCContext(ctx, ef)
		done <- result
	}()
	<-started
	cancel()
	result := <-done
	if result == nil || result.Status != "error" || !strings.Contains(result.Message, context.Canceled.Error()) {
		t.Fatalf("context-aware wrapper ignored cancellation: %+v", result)
	}
}

func TestBroadcastTransportFailureRemainsAmbiguous(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("upstream unavailable")
	})
	b := NewBroadcaster(NewMempool(), c, slog.Default())
	result, err := b.BroadcastToARC(ef)
	if err != nil || result == nil || result.Status != "error" || result.Accepted {
		t.Fatalf("transport ambiguity became a verdict: result=%+v err=%v", result, err)
	}
}

func TestSDKBroadcasterPropagationQueueIsBounded(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tx, err := transaction.NewTransactionFromBytes(ef)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	done := make(chan struct{}, sdkPropagationQueueSize+sdkPropagationWorkers+64)
	c := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(r *http.Request) (*http.Response, error) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		done <- struct{}{}
		return &http.Response{StatusCode: http.StatusInternalServerError, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
	})
	b := NewBroadcaster(NewMempool(), c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	adapter := NewSDKBroadcasterWithLogger(b, slog.New(slog.NewTextHandler(io.Discard, nil)))

	const extra = 64
	total := sdkPropagationQueueSize + sdkPropagationWorkers + extra
	for range total {
		success, failure := adapter.BroadcastCtx(context.Background(), tx)
		if failure != nil || success == nil {
			t.Fatalf("local admission failed during overload: success=%+v failure=%+v", success, failure)
		}
	}
	skipped := adapter.SkippedPropagations()
	if skipped == 0 {
		t.Fatal("overload skipped no external propagation")
	}
	if !b.Mempool().Has(txid) {
		t.Fatal("queue overload lost local mempool admission")
	}

	close(release)
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range total - int(skipped) {
		select {
		case <-done:
		case <-waitCtx.Done():
			t.Fatalf("queued propagation did not drain: %v", waitCtx.Err())
		}
	}
}

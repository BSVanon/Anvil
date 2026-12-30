package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func submitTSingleFlight(t *testing.T, _ string) error {
	tx := submitTTx(t, 2400)
	point := identityTPoint(tx, 0)
	t.Run("clean", func(t *testing.T) {
		n, probe := submitTNewFakeNode(t, point, 0, submitTX)
		require.NoError(t, submitTSendHistorical(t, n, submitTX, tx))
		require.NoError(t, submitTSendHistorical(t, n, submitTX, tx))
		require.Equal(t, 1, probe.callCount())
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER4"))
	})
	n, probe := submitTNewFakeNode(t, point, -1, submitTX)
	_ = submitTSendHistorical(t, n, submitTX, tx)
	require.Positive(t, probe.callCount())
	require.True(t, n.stored(submitTX, point).Found)
	probe.setFailures(0)

	observer := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
	var attempts atomic.Int32
	entered, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	observer.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		if attempts.Add(1) == 1 {
			close(entered)
			if err := faultAwait(ctx, held); err != nil {
				return err
			}
		}
		return observer.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	body, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	encodedTopics, err := json.Marshal([]string{submitTX})
	require.NoError(t, err)
	type result struct {
		status   int
		retry    string
		body     string
		timedOut bool
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	type requestResult struct {
		done chan struct{}
		result
	}
	start := func() *requestResult {
		request := &requestResult{done: make(chan struct{})}
		go func() {
			defer close(request.done)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/overlay/submit", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("X-Topics", string(encodedTopics))
			w := httptest.NewRecorder()
			n.handler.ServeHTTP(w, req)
			request.result = result{w.Code, w.Header().Get("Retry-After"), w.Body.String(), ctx.Err() != nil}
		}()
		t.Cleanup(func() {
			release()
			require.NoError(t, faultAwait(context.WithoutCancel(t.Context()), request.done))
		})
		return request
	}
	join := func(request *requestResult) result {
		select {
		case <-request.done:
			return request.result
		case <-ctx.Done():
			return result{timedOut: true}
		}
	}
	first := start()
	defer release()
	select {
	case <-entered:
	case <-first.done:
		require.False(t, first.timedOut, "first request timed out before reaching resume")
		require.Equal(t, http.StatusServiceUnavailable, first.status)
		return faultCheckRule("ER6", "first request returned with no resume attempt", false)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	secondResult := join(start())
	release()
	firstResult := join(first)
	var refusal struct{ Code string }
	codeErr := json.Unmarshal([]byte(secondResult.body), &refusal)

	return errors.Join(
		faultCheckRule("ER6", "overlapping requests did not take one resume and one retryable response",
			attempts.Load() == 1 && secondResult.status == http.StatusServiceUnavailable &&
				secondResult.retry != "" && codeErr == nil && refusal.Code == "index_completion_pending"),
		faultCheckRule("ER4", "a request waited past its deadline or the first resume failed", !firstResult.timedOut && !secondResult.timedOut && firstResult.status == http.StatusOK),
		submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER4"),
	)
}

// The pinned GASP storage addresses nodes by their actual outpoints.
// Omitting the optional graph association leaves only that storage populated.
func submitTFallbackGraph(t *testing.T, n *faultNode, tx *transaction.Transaction) (gasp.Storage, *transaction.Outpoint) {
	t.Helper()
	graph := v3engine.NewGASPStorage(submitTX, n.rt.v3Eng, nil)
	root := identityTPoint(tx, 0)
	funding := overlaytest.FundingTx()
	proof := funding.MerklePath.Hex()
	require.NoError(t, graph.AppendToGraph(t.Context(), &gasp.Node{RawTx: tx.Hex(), OutputIndex: 0}, nil))
	require.NoError(t, graph.AppendToGraph(t.Context(), &gasp.Node{
		RawTx: funding.Hex(), OutputIndex: tx.Inputs[0].SourceTxOutIndex, Proof: &proof,
	}, nil))
	require.NoError(t, graph.ValidateGraphAnchor(t.Context(), &root))
	return graph, &root
}

func submitTWrappedFallback(t *testing.T, tracker string) error {
	tx := submitTTx(t, 2600)
	point := identityTPoint(tx, 0)
	run := func(t *testing.T, race bool) error {
		n, probe := submitTNewFakeNode(t, point, 0, submitTX)
		n.rt.v3Eng.SLAPTrackers = []string{tracker}
		observer, trace := submitTCountInserts(n, point)
		graph, root := submitTFallbackGraph(t, n, tx)
		send := func() submitTRaceResult {
			return submitTRaceResult{err: graph.FinalizeGraph(t.Context(), root)}
		}
		if race {
			other, otherRoot := submitTFallbackGraph(t, n, tx)
			replies := submitTRace(t, observer, point, []string{submitTX, submitTX}, send, func() submitTRaceResult {
				return submitTRaceResult{err: other.FinalizeGraph(t.Context(), otherRoot)}
			})
			for _, reply := range replies {
				require.NoError(t, reply.err)
			}
		} else {
			require.NoError(t, send().err)
		}
		require.True(t, n.stored(submitTX, point).Found)
		return faultCheckRule("ER6", "two calls through the wrapped fallback reached the output batch", trace.count(submitTX) == 1 && probe.callCount() == 1)
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}

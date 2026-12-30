package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestSubmitTBusyDuringOriginal(t *testing.T) {
	t.Run("matching-token", submitTBusyMatchingToken)
	t.Run("different-token", submitTBusyDifferentToken)
}

func submitTBusyMatchingToken(t *testing.T) {
	submitTSetup(t)
	tx := newIdentityTFixture(t).tx(t, 41, true)
	point := identityTPoint(tx, 0)
	n := newFaultNode(t, t.TempDir(), nil, true)
	probe := submitTNewProbe(n, submitTFake, identityTTopic, point, 0)
	builtin := submitTObserveAdmission(t, n, identityTService, identityTTopic, point)
	var builtinCalls atomic.Int32
	builtin.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		builtinCalls.Add(1)
		return builtin.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	observer := submitTObserveAdmission(t, n, submitTFake, identityTTopic, point)
	entered, held := make(chan overlayctx.IntentToken, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	var attempts atomic.Int32
	observer.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		if attempts.Add(1) == 1 {
			token, _ := overlayctx.IntentTokenFromContext(ctx)
			entered <- token
			if err := faultAwait(ctx, held); err != nil {
				return err
			}
		}
		return observer.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	start := func(route string) <-chan faultResponse {
		done := make(chan faultResponse, 1)
		go func() { done <- n.submitHTTP(route, tx, identityTTopic) }()
		return done
	}
	join := func(done <-chan faultResponse) faultResponse {
		t.Helper()
		select {
		case reply := <-done:
			return reply
		case <-time.After(2 * time.Second):
			t.Fatal("submit did not return")
			return faultResponse{}
		}
	}
	first := make(chan error, 1)
	go func() { first <- submitTSendHistorical(t, n, identityTTopic, tx) }()
	defer func() {
		release()
		select {
		case err := <-first:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Error("original submit did not return after release")
		}
		require.EqualValues(t, 1, attempts.Load())
		require.EqualValues(t, 1, builtinCalls.Load())
		require.Equal(t, 1, probe.callCount())
	}()
	var token overlayctx.IntentToken
	select {
	case token = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("original submit did not reach its admission callback")
	}
	pair := storage.OwedPair{Topic: identityTTopic, Txid: point.Txid}
	record, err := n.rt.anvilStore.ReadOwed(pair)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.NotNil(t, record.Intent)
	require.Equal(t, token, *record.Intent)
	require.Equal(t, []uint32{point.Index}, record.Vouts)
	for _, route := range []string{"/submit", "/overlay/submit"} {
		reply := join(start(route))
		require.Equal(t, http.StatusServiceUnavailable, reply.Status, "%s: %s", route, reply.Body)
		require.NotEmpty(t, reply.RetryAfter, route)
		require.Contains(t, string(reply.Body), `"code":"index_completion_pending"`, route)
	}
	v3engine.RetryOwedDue(t.Context(), n.rt.v3Eng, time.Now())
	require.EqualValues(t, 1, attempts.Load())
	require.Zero(t, probe.callCount())
}

type submitTBusyTracker struct {
	chaintracker.ChainTracker
	hold func(context.Context) error
}

func (s submitTBusyTracker) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	if err := s.hold(ctx); err != nil {
		return false, err
	}
	return s.ChainTracker.IsValidRootForHeight(ctx, root, height)
}

func submitTBusyDifferentToken(t *testing.T) {
	submitTSetup(t)
	tx := newIdentityTFixture(t).tx(t, 42, true)
	point := identityTPoint(tx, 0)
	n := newFaultNode(t, t.TempDir(), nil, true)
	submitTNewProbe(n, submitTFake, identityTTopic, point, 0)
	observer := submitTObserveAdmission(t, n, submitTFake, identityTTopic, point)
	fail := errors.New("transient admission failure")
	var recovered atomic.Bool
	observer.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		if !recovered.Load() {
			return fail
		}
		return observer.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	require.ErrorIs(t, submitTSendHistorical(t, n, identityTTopic, tx), fail)
	pair := storage.OwedPair{Topic: identityTTopic, Txid: point.Txid}
	record, err := n.rt.anvilStore.ReadOwed(pair)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.NotNil(t, record.Intent)

	entered, held := make(chan overlayctx.IntentToken, 1), make(chan struct{})
	var firstValidation atomic.Bool
	// The owed record also fences the duplicate check. Hold the new call
	// during verification, before the engine can take that duplicate path.
	n.rt.v3Eng.ChainTracker = submitTBusyTracker{n.rt.v3Eng.ChainTracker, func(ctx context.Context) error {
		if !firstValidation.CompareAndSwap(false, true) {
			return nil
		}
		token, _ := overlayctx.IntentTokenFromContext(ctx)
		entered <- token
		return faultAwait(ctx, held)
	}}
	done := make(chan error, 1)
	go func() { done <- submitTSendHistorical(t, n, identityTTopic, tx) }()
	defer func() {
		close(held)
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Error("new submit did not return after release")
		}
	}()
	select {
	case token := <-entered:
		require.NotZero(t, token)
		require.NotEqual(t, *record.Intent, token)
	case <-time.After(2 * time.Second):
		t.Fatal("new submit did not enter the engine after the failed preflight")
	}
	recovered.Store(true)
	for _, route := range []string{"/submit", "/overlay/submit"} {
		reply := n.submitHTTP(route, tx, identityTTopic)
		require.Equal(t, http.StatusServiceUnavailable, reply.Status, "%s: %s", route, reply.Body)
		require.NotEmpty(t, reply.RetryAfter, route)
		require.Contains(t, string(reply.Body), `"code":"index_completion_pending"`, route)
	}
}

func TestOverlayCompletionWorkerTickAndShutdown(t *testing.T) {
	tx := submitTTx(t, 2402)
	point := identityTPoint(tx, 0)
	started := time.Now()
	n, _ := submitTNewFakeNode(t, point, 0, submitTX)
	observer := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
	entered, cancelled, held := make(chan struct{}), make(chan struct{}), make(chan struct{})
	exited := make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	defer release()
	observer.admit = func(ctx context.Context, _ *engine.OutputAdmittedByTopic) error {
		close(entered)
		defer close(exited)
		select {
		case <-ctx.Done():
			close(cancelled)
			<-held
		case <-held:
		}
		return context.Canceled
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), submitTX, tx.TxID(), []uint32{0}, nil, beef, nil))
	select {
	case <-entered:
		require.GreaterOrEqual(t, time.Since(started), time.Minute, "retry ran before its first tick")
	case <-time.After(70 * time.Second):
		t.Fatal("wired completion worker did not run on its first tick")
	}

	stopped := make(chan bool, 1)
	go func() {
		n.close()
		select {
		case <-exited:
			stopped <- true
		default:
			stopped <- false
		}
	}()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Error("shutdown did not cancel the stalled admission")
	}
	release()
	select {
	case joined := <-stopped:
		require.True(t, joined, "shutdown returned before the callback exited")
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not join the worker")
	}
	db, err := leveldb.OpenFile(filepath.Join(n.dir, "overlay"), nil)
	require.NoError(t, err)
	defer db.Close()
	owed, err := storage.New(db).HasOwed(submitTX, tx.TxID())
	require.NoError(t, err)
	require.True(t, owed)
}

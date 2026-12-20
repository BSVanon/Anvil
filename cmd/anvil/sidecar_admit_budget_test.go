package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type budgetCount struct {
	held, peak, acquired atomic.Int64
}

func (c *budgetCount) observe(delta int64) {
	held := c.held.Add(delta)
	for prior := c.peak.Load(); held > prior; prior = c.peak.Load() {
		if c.peak.CompareAndSwap(prior, held) {
			break
		}
	}
	if delta > 0 {
		c.acquired.Add(1)
	}
}

func admissionBudgetTopics(t *testing.T, count int, upstream string) (*sidecar.Registry, []string, map[string][]byte) {
	t.Helper()
	reg := sidecar.New(t.TempDir(), nil)
	catalog := make(map[string]bool)
	topics := make(map[string][]byte)
	names := make([]string, count)
	for i := range names {
		topic := fmt.Sprintf("tm_filter%c", 'a'+i)
		names[i] = topic
		catalog[topic] = true
		topics[topic] = declaredKnobJSON(topic, "all_outputs", "")
	}
	const unbound = "tm_unbound"
	topics[unbound] = declaredKnobJSON(unbound, "all_outputs", "")
	reg.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: catalog})
	entry := sidecar.DefaultEntry("decision", upstream)
	entry.AdmissionTopics = names
	require.NoError(t, reg.Add(entry))
	return reg, names, topics
}

func TestGASPBoundPageAndAdmissionBudgets(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anvil/admit" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		timer := time.NewTimer(75 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			_, _ = io.WriteString(w, `{"admit":[0]}`)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	reg, bound, topics := admissionBudgetTopics(t, 6, server.URL)
	source, _, _, sourceStore := newDeclaredKnobEngineWithConfig(t, topics, nil, false, nil)
	target, _, _, store := newDeclaredKnobEngineWithConfig(t, topics, nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
	const score = 1000
	sourceStore.SetClock(func() time.Time { return time.Unix(score, 0) })
	body, tx := decisionBEEFAtSize(t, 15<<20, 1)
	all := append(append([]string(nil), bound...), "tm_unbound")
	_, err := v3engine.Submit(t.Context(), source.Engine, overlay.TaggedBEEF{Topics: all, Beef: body}, engine.SubmitModeHistorical, nil)
	require.NoError(t, err)
	outpoint := transaction.Outpoint{Txid: *tx.TxID()}
	mux := canonicalGASPMux(source.Engine)
	mux.HandleFunc("/member/requestSyncResponse", source.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", source.MemberRequestForeignGASPNode)
	client := &gaspPeerClient{handler: mux}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var pages, bytes budgetCount
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, gaspPageBudgetObserverKey{}, pages.observe)
	ctx = sidecar.ObserveAdmissionBudget(ctx, bytes.observe)

	// A run whose deadline expires waiting for a page holds its cursor and
	// never starts materializing graph replies.
	require.NoError(t, boundGASPPages.Acquire(ctx, boundGASPPageLimit))
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	reached, err := syncCanonicalGASPPages(short, target.Engine, bound[0], standardSyncPeer, standardSyncPeer, standardSyncPeer, 1, 0, client, logger, nil)
	stop()
	boundGASPPages.Release(boundGASPPageLimit)
	require.ErrorIs(t, err, errGASPPageCapacity)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, isGASPNodeStateFailure(err))
	require.Zero(t, reached)
	saved, err := store.GetLastInteraction(ctx, standardSyncPeer, bound[0])
	require.NoError(t, err)
	require.Zero(t, saved)
	require.False(t, reg.AdmissionPaused(bound[0]))
	require.Zero(t, pages.acquired.Load())

	var workers sync.WaitGroup
	for i, topic := range bound {
		workers.Go(func() {
			if i%2 == 0 {
				cursor, err := syncCanonicalGASPPages(ctx, target.Engine, topic, standardSyncPeer, standardSyncPeer, standardSyncPeer, 1, 0, client, logger, nil)
				assertGASPBudgetCursor(t, topic, cursor, err, score)
				return
			}
			cursor, err := syncMemberGASPPages(ctx, target.Engine, topic, standardSyncPeer, memberGASPEndpoint(standardSyncPeer), 1, memberSyncCursor{}, client, logger, nil, store)
			assertGASPBudgetCursor(t, topic, cursor.Score, err, score)
			if cursor.After == nil || *cursor.After != outpoint {
				t.Errorf("%s: named cursor outpoint = %v, want %v", topic, cursor.After, outpoint)
			}
		})
	}
	workers.Wait()
	for i, topic := range bound {
		if i%2 == 0 {
			saved, err := store.GetLastInteraction(ctx, standardSyncPeer, topic)
			require.NoError(t, err)
			require.EqualValues(t, score, saved)
		} else {
			saved, after, err := store.GetMemberSyncCursor(ctx, standardSyncPeer, topic)
			require.NoError(t, err)
			require.EqualValues(t, score, saved)
			require.Equal(t, &outpoint, after)
		}
		_, err := store.FindOutput(ctx, &outpoint, &topic, nil, false)
		require.NoError(t, err)
		require.False(t, reg.AdmissionPaused(topic))
	}
	// The funding transaction and root each run through anchor and historical admission.
	require.EqualValues(t, 4*len(bound), calls.Load())
	require.Equal(t, calls.Load(), bytes.acquired.Load())
	require.Positive(t, bytes.peak.Load())
	require.LessOrEqual(t, bytes.peak.Load(), sidecar.AdmissionDecisionBytes)
	require.EqualValues(t, boundGASPPageLimit, pages.peak.Load())
	require.Zero(t, bytes.held.Load())
	require.Zero(t, pages.held.Load())

	pageCount, byteCount := pages.acquired.Load(), bytes.acquired.Load()
	cursor, err := syncCanonicalGASPPages(ctx, target.Engine, "tm_unbound", standardSyncPeer, standardSyncPeer, standardSyncPeer, 1, 0, client, logger, nil)
	require.NoError(t, err)
	require.EqualValues(t, score, cursor)
	require.Equal(t, pageCount, pages.acquired.Load())
	require.Equal(t, byteCount, bytes.acquired.Load())
}

func assertGASPBudgetCursor(t *testing.T, topic string, cursor float64, err error, want float64) {
	t.Helper()
	if err != nil || cursor != want {
		t.Errorf("%s: cursor = %v, err = %v, want %v", topic, cursor, err, want)
	}
}

func TestConcurrentSubmitsShareAdmissionBudget(t *testing.T) {
	entered := make(chan struct{}, 3)
	proceed := make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anvil/admit" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-proceed:
			_, _ = io.WriteString(w, `{"admit":[0]}`)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	reg, topics, declarations := admissionBudgetTopics(t, 3, server.URL)
	handler, _, _, store := newDeclaredKnobEngineWithConfig(t, declarations, nil, false, func(c *v3engine.Config) { c.Sidecars = reg })
	handler.Guard = routeguard.New(1<<30, 4, 4, 5*time.Second)
	short := v3engine.NewHandlers(handler.Engine)
	short.Guard = handler.Guard
	short.SubmitTimeout = 1200 * time.Millisecond
	body, tx := decisionBEEFAtSize(t, 15<<20, 1)
	var bytesHeld budgetCount
	ctx := sidecar.ObserveAdmissionBudget(t.Context(), bytesHeld.observe)
	submit := func(h *v3engine.Handlers, topic string, i int) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(body)).WithContext(ctx)
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("X-Topics", fmt.Sprintf("[%q]", topic))
		w := httptest.NewRecorder()
		h.Submit(w, r)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 2)
	var workers sync.WaitGroup
	defer func() {
		unblock()
		workers.Wait()
	}()
	for i, topic := range topics[:2] {
		workers.Go(func() { done <- submit(handler, topic, i) })
	}
	for range 2 {
		select {
		case <-entered:
		case w := <-done:
			t.Fatalf("submit exited before its decision was held: %d %s", w.Code, w.Body)
		case <-time.After(15 * time.Second):
			t.Fatal("two concurrent sidecar decisions never entered")
		}
	}

	blocked := submit(short, topics[2], 2)
	require.Equal(t, http.StatusServiceUnavailable, blocked.Code, blocked.Body.String())
	require.Contains(t, blocked.Body.String(), sidecar.FilterUnavailableCode)
	require.NotEmpty(t, blocked.Header().Get("Retry-After"))
	require.EqualValues(t, 2, bytesHeld.acquired.Load())
	require.False(t, reg.AdmissionPaused(topics[2]))
	applied, err := store.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Topic: topics[2], Txid: tx.TxID()})
	require.NoError(t, err)
	require.False(t, applied)
	outpoint := transaction.Outpoint{Txid: *tx.TxID()}
	_, err = store.FindOutput(ctx, &outpoint, &topics[2], nil, false)
	require.ErrorIs(t, err, engine.ErrNotFound)

	unblock()
	for range 2 {
		result := <-done
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	}
	result := submit(handler, topics[2], 2)
	require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	require.EqualValues(t, 3, bytesHeld.acquired.Load())
	_, err = store.FindOutput(ctx, &outpoint, &topics[2], nil, false)
	require.NoError(t, err)
	require.LessOrEqual(t, bytesHeld.peak.Load(), sidecar.AdmissionDecisionBytes)
	require.Zero(t, bytesHeld.held.Load())

	result = submit(handler, "tm_unbound", 3)
	require.Equal(t, http.StatusOK, result.Code, result.Body.String())
	lookup := httptest.NewRequest(http.MethodPost, "/lookup",
		bytes.NewBufferString(`{"service":"ls_unbound","query":{}}`)).WithContext(ctx)
	lookupResult := httptest.NewRecorder()
	handler.Lookup(lookupResult, lookup)
	require.Equal(t, http.StatusOK, lookupResult.Code)
	require.EqualValues(t, 3, bytesHeld.acquired.Load())
}

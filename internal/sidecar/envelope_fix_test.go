package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const appTopic = "app:events"

func envelopeBody(payload string) func() ([]byte, error) {
	return func() ([]byte, error) {
		return json.Marshal(map[string]any{"type": "data", "topic": appTopic, "payload": payload, "ttl": 60})
	}
}

func envelopePayload(r *http.Request) string {
	var question struct {
		Payload string `json:"payload"`
	}
	_ = json.NewDecoder(r.Body).Decode(&question)
	return question.Payload
}

// BROAD 1: any valid data topic can be bound, with no host declaration or
// rule pin, and the binding survives a restart.
func TestEnvelopeBindingNeedsNoDeclaration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"admit":true}`))
	}))
	t.Cleanup(server.Close)
	reg := New(t.TempDir(), nil)
	entry := DefaultEntry("filter", server.URL)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Add(entry))
	restarted := New(filepath.Dir(reg.path), nil)
	require.NoError(t, restarted.Load())
	require.NotNil(t, restarted.binding(envelopeBinding, appTopic).service)
	require.NoError(t, restarted.AdmitEnvelope(t.Context(), appTopic, envelopeBody("allowed")))
}

// BROAD 2 and NARROW 8: a local concurrency refusal is retryable, is not an
// outage, and happens before the request is encoded.
func TestEnvelopeCapacityRefusalIsNotAnOutage(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var asked atomic.Int32
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if envelopePayload(r) == "slow" {
			once.Do(func() { close(started) })
			<-release
		}
		_, _ = w.Write([]byte(`{"admit":true}`))
	})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // runs before the server closes, even after a failure
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics, entry.MaxConcurrent = []string{appTopic}, 1
	require.NoError(t, reg.Set(entry))
	done := make(chan error, 1)
	go func() { done <- reg.AdmitEnvelope(context.Background(), appTopic, envelopeBody("slow")) }()
	<-started
	encoded := false
	err := reg.AdmitEnvelope(t.Context(), appTopic, func() ([]byte, error) {
		encoded = true
		return envelopeBody("second")()
	})
	require.ErrorIs(t, err, ErrFilterBusy)
	require.ErrorIs(t, err, ErrFilterUnavailable, "callers still see a retryable refusal")
	require.False(t, encoded, "the slot is taken before the request is encoded")
	unblock()
	require.NoError(t, <-done)
	require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("third")))
	require.Equal(t, int32(2), asked.Load(), "the capacity refusal paused nothing")
	require.Empty(t, reg.envelopeOutages.owed, "a capacity refusal is not an outage")
}

// recoveries collects the topics RunEnvelopeRecovery reports.
func recoveries(t *testing.T, reg *Registry) <-chan string {
	t.Helper()
	recovered := make(chan string, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); reg.RunEnvelopeRecovery(ctx, func(topic string) { recovered <- topic }) }()
	t.Cleanup(func() { cancel(); <-done })
	return recovered
}

func expectRecovery(t *testing.T, recovered <-chan string, want bool) {
	t.Helper()
	select {
	case topic := <-recovered:
		require.True(t, want, "unexpected recovery of %s", topic)
		require.Equal(t, appTopic, topic)
	case <-time.After(300 * time.Millisecond):
		require.False(t, want, "the topic was not recovered")
	}
}

func probeService(t *testing.T, reg *Registry, name string) {
	t.Helper()
	reg.mu.RLock()
	svc := reg.services[name]
	reg.mu.RUnlock()
	require.NotNil(t, svc)
	reg.probe(t.Context(), svc)
}

// Review B2: one envelope's own error never holds back recovery. After an
// outage, a passing health probe or any definite answer recovers the topic
// even while one request keeps failing.
func TestEnvelopeRequestErrorNeverBlocksRecovery(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load() && r.Method == http.MethodPost:
			panic(http.ErrAbortHandler) // unreachable: no response
		case down.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
		case envelopePayload(r) == "A":
			http.Error(w, "unprocessable", http.StatusUnprocessableEntity)
		default:
			_, _ = w.Write([]byte(`{"admit":true}`))
		}
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("B")), ErrFilterUnavailable)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("A")), ErrFilterUnavailable)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, false) // the side-car is still down

	down.Store(false)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("A")), ErrFilterUnavailable)
	probeService(t, reg, entry.Name)
	expectRecovery(t, recovered, true) // a passing probe, though A still fails

	down.Store(true)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("A")), ErrFilterUnavailable)
	down.Store(false)
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("A")), ErrFilterUnavailable)
	require.NoError(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("C")))
	expectRecovery(t, recovered, true) // a definite answer after a connection failure
	expectRecovery(t, recovered, false)
}

// NARROW 5: a replacement binding never receives a body refused by the
// binding before it. The topic is recovered once the replacement is
// reachable.
func TestReplacedEnvelopeBindingNeverSeesRefusedBody(t *testing.T) {
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler) // unreachable: the outage the new binding recovers
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	recovered := recoveries(t, reg)
	require.Error(t, reg.AdmitEnvelope(t.Context(), appTopic, envelopeBody("refused by the first binding")))
	require.NoError(t, reg.Remove(entry.Name))

	var posts, leaked atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		if envelopePayload(r) == "refused by the first binding" {
			leaked.Add(1)
		}
		_, _ = w.Write([]byte(`{"admit":true}`))
	}))
	t.Cleanup(second.Close)
	replacement := DefaultEntry("replacement", second.URL)
	replacement.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Add(replacement))
	probeService(t, reg, replacement.Name)
	expectRecovery(t, recovered, true)
	require.Zero(t, posts.Load(), "recovery sends no envelope to the replacement")
	require.Zero(t, leaked.Load())
}

// Item 6: an envelope whose filter request would pass the cap is refused
// for good. It is not retryable, asks nothing and owes no recovery.
func TestOversizeEnvelopeIsPermanentlyRefused(t *testing.T) {
	var asked atomic.Int32
	reg, entry := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"admit":true}`))
	})
	entry, _ = reg.Get(entry.Name)
	entry.EnvelopeTopics = []string{appTopic}
	require.NoError(t, reg.Set(entry))
	err := reg.AdmitEnvelope(t.Context(), appTopic, func() ([]byte, error) {
		return bytes.Repeat([]byte("x"), envelopeRequestCap+1), nil
	})
	require.ErrorIs(t, err, ErrEnvelopeTooLarge)
	require.NotErrorIs(t, err, ErrFilterUnavailable, "a permanent refusal is not retryable")
	require.Zero(t, asked.Load())
	require.Empty(t, reg.envelopeOutages.owed)
}

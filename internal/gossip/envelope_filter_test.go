package gossip

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

const filteredTopic = "topic:filtered"

func envelopeRegistry(t *testing.T, handler http.HandlerFunc) (*sidecar.Registry, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	reg := sidecar.New(t.TempDir(), nil)
	entry := sidecar.DefaultEntry("filter", upstream.URL)
	entry.EnvelopeTopics = []string{filteredTopic}
	require.NoError(t, reg.Add(entry))
	return reg, upstream
}

func filteredEnvelope(t *testing.T, payload string) *envelope.Envelope {
	t.Helper()
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	env := &envelope.Envelope{Type: "data", Topic: filteredTopic, Payload: payload, Timestamp: time.Now().Unix(), TTL: 60, Durable: true}
	env.Sign(key)
	return env
}

func TestMeshEnvelopeFilterOutcomes(t *testing.T) {
	for _, outcome := range []string{"allow", "refuse", "down", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			for _, input := range []string{"live", "catch-up", "class-catch-up"} {
				t.Run(input, func(t *testing.T) {
					reg, upstream := envelopeRegistry(t, func(w http.ResponseWriter, r *http.Request) {
						switch outcome {
						case "timeout":
							_, _ = io.Copy(io.Discard, r.Body)
							select {
							case <-r.Context().Done():
							case <-time.After(5 * time.Second):
							}
						case "refuse":
							_, _ = io.WriteString(w, `{"admit":false}`)
						default:
							_, _ = io.WriteString(w, `{"admit":true}`)
						}
					})
					if outcome == "down" {
						upstream.Close()
					}
					scene := newSteadyStateScenario(t, "open-public-class")
					scene.manager.envelopeFilter = reg
					env := filteredEnvelope(t, input)
					identity, key := scene.sourceID, scene.sourceKey
					typ, payload := MsgData, any(env)
					if input != "live" {
						typ, payload = MsgDataResponse, DataResponsePayload{Topic: filteredTopic, Envelopes: []*envelope.Envelope{env}}
					}
					if input == "class-catch-up" {
						identity, key = scene.classID, scene.classKey
						scene.manager.noteClassCatchUpRequest(identity, filteredTopic)
					}
					frame, err := Encode(typ, payload)
					require.NoError(t, err)
					require.NoError(t, scene.manager.handleMessage(identity, key.PubKey(), frame))
					if outcome == "allow" {
						require.Equal(t, 1, scene.store.CountDurable())
						if input == "live" {
							require.Positive(t, pathWriteCount(scene, sendEnvelope))
						}
					} else {
						require.Zero(t, scene.store.CountDurable())
						require.Zero(t, pathWriteCount(scene, sendEnvelope))
					}
				})
			}
		})
	}
}

func TestBoundMeshValidationOmitsBodyFromLogs(t *testing.T) {
	reg, _ := envelopeRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid envelopes must not reach the filter")
		w.WriteHeader(http.StatusBadRequest)
	})
	scene := newSteadyStateScenario(t, "open")
	scene.manager.envelopeFilter = reg
	var logs bytes.Buffer
	scene.manager.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	const bodyMarker = "private envelope model value"
	env := filteredEnvelope(t, "private envelope payload")
	env.Monetization = &envelope.Monetization{Model: bodyMarker}
	frame, err := Encode(MsgData, env)
	require.NoError(t, err)
	require.NoError(t, scene.manager.handleMessage(scene.sourceID, scene.sourceKey.PubKey(), frame))
	require.Zero(t, scene.store.CountDurable())
	require.NotContains(t, logs.String(), bodyMarker)
	require.NotContains(t, logs.String(), env.Payload)
}

// Item 1: after an outage the bound node reconnects the v3.10.1-shaped
// peer, whichever side dialled, and the new connection's ordinary catch-up
// delivers the envelope the peer still holds.
func TestEnvelopeOutageRecoversAcrossUnboundMeshPeer(t *testing.T) {
	for _, boundDials := range []bool{true, false} {
		name := "bound node dials"
		if !boundDials {
			name = "old peer dials"
		}
		t.Run(name, func(t *testing.T) { exerciseOutageRecovery(t, boundDials) })
	}
}

func exerciseOutageRecovery(t *testing.T, boundDials bool) {
	var unavailable atomic.Bool
	requests := make(chan bool, 20)
	reg, _ := envelopeRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		var question envelope.Envelope
		if json.NewDecoder(r.Body).Decode(&question) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		down := unavailable.Load()
		select {
		case requests <- down:
		default:
		}
		if down {
			http.Error(w, "private upstream detail", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"admit":true}`)
	})
	old := newEnvelopeMeshNode(t, nil)
	bound := newEnvelopeMeshNode(t, reg)
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	workers.Go(func() { bound.RunEnvelopeReconnects(ctx) })
	workers.Go(func() { reg.RunEnvelopeRecovery(ctx, bound.RecoverEnvelopeTopic) })
	t.Cleanup(func() { cancel(); workers.Wait() })
	dialer, listener := bound, old
	if !boundDials {
		dialer, listener = old, bound
	}
	server := httptest.NewServer(listener.MeshHandler())
	t.Cleanup(server.Close)
	workers.Go(func() { dialer.ConnectSeedWithReconnect(ctx, "ws"+server.URL[len("http"):], 100*time.Millisecond) })
	require.Eventually(t, func() bool { return containsEnvelopeInterest(old, filteredTopic) }, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool { return len(bound.admittedPeers("")) == 1 }, 5*time.Second, 20*time.Millisecond)

	unavailable.Store(true)
	recoverable := filteredEnvelope(t, "retained by legacy peer")
	require.NoError(t, old.store.Ingest(recoverable))
	old.BroadcastEnvelope(recoverable)
	select {
	case down := <-requests:
		require.True(t, down)
	case <-time.After(5 * time.Second):
		t.Fatal("bound peer did not ask its filter")
	}
	require.Zero(t, bound.store.CountDurable())

	// A failed local decision has no source from which to pull this envelope.
	missing := filteredEnvelope(t, "held by no peer")
	require.ErrorIs(t, reg.AdmitEnvelope(t.Context(), filteredTopic, missing.Marshal), sidecar.ErrFilterUnavailable)
	unavailable.Store(false)
	// A definite answer is the filter's recovery signal.
	fromBound := filteredEnvelope(t, "sent back to old peer")
	require.NoError(t, reg.AdmitEnvelope(t.Context(), filteredTopic, fromBound.Marshal))
	require.Eventually(t, func() bool { return bound.store.CountDurable() == 1 }, 15*time.Second, 25*time.Millisecond)
	result, err := bound.store.QueryGossipTopicPrefix(filteredTopic, 10, envelope.PageCursor{}, false, true)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, recoverable.Key(), result[0].Key())

	// The bound node can still send an ordinary live envelope to the old peer.
	require.Eventually(t, func() bool {
		return len(bound.admittedPeers("")) == 1 && containsEnvelopeInterest(bound, filteredTopic)
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, bound.store.Ingest(fromBound))
	bound.BroadcastEnvelope(fromBound)
	require.Eventually(t, func() bool { return old.store.CountDurable() == 2 }, 5*time.Second, 25*time.Millisecond)
}

func newEnvelopeMeshNode(t *testing.T, filter EnvelopeFilter) *Manager {
	t.Helper()
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	m := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t), Store: store,
		LocalInterests: []string{filteredTopic}, EnvelopeFilter: filter,
	})
	t.Cleanup(m.Stop)
	return m
}

func containsEnvelopeInterest(m *Manager, topic string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, prefixes := range m.interests {
		if topicMatchesPrefixes(prefixes, topic) {
			return true
		}
	}
	return false
}

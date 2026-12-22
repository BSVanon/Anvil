package gossip

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/stretchr/testify/require"
)

// Item 1 (review N1): a filter that fails on one envelope a peer holds,
// while its health probes pass, is no outage. The peer is never reconnected
// for recovery, however many catch-ups ask again.
func TestEnvelopeRequestFailureWithPassingProbesNeverReconnectsPeer(t *testing.T) {
	var asked atomic.Int32
	reg, _ := envelopeRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK) // the health probe passes
			return
		}
		var question envelope.Envelope
		_ = json.NewDecoder(r.Body).Decode(&question)
		asked.Add(1)
		http.Error(w, "this one envelope fails", http.StatusInternalServerError)
	})
	old := newEnvelopeMeshNode(t, nil)
	bound := newEnvelopeMeshNode(t, reg)
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	workers.Go(func() { bound.RunEnvelopeReconnects(ctx) })
	workers.Go(func() { reg.RunEnvelopeRecovery(ctx, bound.RecoverEnvelopeTopic) })
	t.Cleanup(func() { cancel(); workers.Wait() })
	server := httptest.NewServer(bound.MeshHandler())
	t.Cleanup(server.Close)
	workers.Go(func() { old.ConnectSeedWithReconnect(ctx, "ws"+server.URL[len("http"):], 100*time.Millisecond) })
	require.Eventually(t, func() bool { return len(bound.admittedPeers("")) == 1 && containsEnvelopeInterest(old, filteredTopic) }, 5*time.Second, 20*time.Millisecond)
	identity := bound.admittedPeers("")[0].identity
	connectedAt, ok := bound.peerConnectedAt(identity)
	require.True(t, ok)

	held := filteredEnvelope(t, "held by the peer")
	require.NoError(t, old.store.Ingest(held))
	old.BroadcastEnvelope(held)
	require.Eventually(t, func() bool { return asked.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
	require.Zero(t, bound.store.CountDurable())

	workers.Go(func() { reg.Run(ctx) }) // the first probe passes at once
	time.Sleep(3 * time.Second)         // two reconnect ticks and a probe
	again, ok := bound.peerConnectedAt(identity)
	require.True(t, ok)
	require.True(t, again.Equal(connectedAt), "the peer was reconnected after a request-specific failure")
	require.Zero(t, bound.store.CountDurable())
}

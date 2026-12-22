package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

// envelopePeerHarness is a manager with one admitted peer whose received
// frames arrive on the channel.
func envelopePeerHarness(t *testing.T) (*Manager, admittedSendPeer, <-chan []byte) {
	t.Helper()
	manager, target, received := newFloorWriterHarness(t, false)
	manager.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	managerLocal, ok := manager.admittedPeer(target.identity)
	require.True(t, ok)
	return manager, managerLocal, received
}

// testSocket is one admitted socket of a remote identity.
type testSocket struct {
	mesh     *MeshPeer
	target   admittedSendPeer
	received <-chan []byte
}

// connectTestSocket admits a new socket for remoteKey on m, as a redial
// would, connected at connectedAt.
func connectTestSocket(t *testing.T, m *Manager, localKey, remoteKey *ec.PrivateKey, connectedAt time.Time) testSocket {
	t.Helper()
	left, right := newMemoryHomeTransportPair()
	local := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	remote := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, remoteKey), Transport: right})
	received := make(chan []byte, 16)
	remote.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	require.NoError(t, local.Start())
	require.NoError(t, remote.Start())
	t.Cleanup(func() { _ = local.Stop(); _ = remote.Stop() })
	identity := keyIdentity(remoteKey)
	mp := &MeshPeer{Peer: local, IdentityPK: remoteKey.PubKey(), admitted: true, ConnectedAt: connectedAt}
	m.mu.Lock()
	m.peers[identity] = mp
	m.mu.Unlock()
	target, ok := m.admittedPeer(identity)
	require.True(t, ok)
	return testSocket{mesh: mp, target: target, received: received}
}

func keyIdentity(key *ec.PrivateKey) string { return fmt.Sprintf("%x", key.PubKey().Compressed()) }

// filterRegistry binds topic with max_concurrent set and counts how often
// each payload is asked.
type filterRegistry struct {
	*sidecar.Registry
	mu    sync.Mutex
	asked map[string]int
}

func newFilterRegistry(t *testing.T, maxConcurrent int, decide func(payload string, w http.ResponseWriter)) *filterRegistry {
	t.Helper()
	return newTopicFilterRegistry(t, filteredTopic, maxConcurrent, decide)
}

func newTopicFilterRegistry(t *testing.T, topic string, maxConcurrent int, decide func(payload string, w http.ResponseWriter)) *filterRegistry {
	t.Helper()
	f := &filterRegistry{asked: make(map[string]int)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var question envelope.Envelope
		if json.NewDecoder(r.Body).Decode(&question) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.asked[question.Payload]++
		f.mu.Unlock()
		decide(question.Payload, w)
	}))
	t.Cleanup(upstream.Close)
	f.Registry = sidecar.New(t.TempDir(), nil)
	entry := sidecar.DefaultEntry("filter", upstream.URL)
	entry.EnvelopeTopics, entry.MaxConcurrent = []string{topic}, maxConcurrent
	require.NoError(t, f.Add(entry))
	return f
}

func (f *filterRegistry) count(payload string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked[payload]
}

func admitTrue(_ string, w http.ResponseWriter) { _, _ = io.WriteString(w, `{"admit":true}`) }

func withStore(t *testing.T, m *Manager) *envelope.Store {
	t.Helper()
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	m.store = store
	return store
}

func readRequest(t *testing.T, received <-chan []byte, wait time.Duration) (DataRequestPayload, bool) {
	t.Helper()
	select {
	case raw := <-received:
		msg, err := Decode(raw)
		require.NoError(t, err)
		require.Equal(t, MsgDataRequest, msg.Type)
		var req DataRequestPayload
		require.NoError(t, json.Unmarshal(msg.Data, &req))
		return req, true
	case <-time.After(wait):
		return DataRequestPayload{}, false
	}
}

// pageAfter answers req from rows, pageSize at a time, like a responder.
func pageAfter(rows []*envelope.Envelope, req DataRequestPayload, pageSize int) DataResponsePayload {
	start := 0
	if req.Cursor != nil {
		for i, env := range rows {
			if envelope.CursorFor(env) == *req.Cursor {
				start = i + 1
			}
		}
	}
	end := min(start+pageSize, len(rows))
	resp := DataResponsePayload{Topic: req.Topic, Envelopes: rows[start:end]}
	if end < len(rows) {
		cursor := envelope.CursorFor(rows[end-1])
		resp.HasMore, resp.NextCursor = true, &cursor
	}
	return resp
}

func deliverPage(t *testing.T, m *Manager, from admittedSendPeer, resp DataResponsePayload) {
	t.Helper()
	frame, err := Encode(MsgDataResponse, resp)
	require.NoError(t, err)
	require.NoError(t, m.handleMessage(from.identity, from.identityPK, frame))
}

// serveCatchUp answers every request arriving on received from rows, a
// page of pageSize at a time, until a request goes unanswered for wait.
func serveCatchUp(t *testing.T, m *Manager, from testSocket, rows []*envelope.Envelope, pageSize int, wait time.Duration) int {
	t.Helper()
	served := 0
	for {
		req, ok := readRequest(t, from.received, wait)
		if !ok {
			return served
		}
		served++
		deliverPage(t, m, from.target, pageAfter(rows, req, pageSize))
	}
}

func filteredRows(t *testing.T, payloads ...string) []*envelope.Envelope {
	t.Helper()
	rows := make([]*envelope.Envelope, 0, len(payloads))
	for _, payload := range payloads {
		rows = append(rows, filteredEnvelope(t, payload))
	}
	return rows
}

func TestBoundCatchUpReadFailureWithholdsTerminalPage(t *testing.T) {
	m, peer, received := envelopePeerHarness(t)
	reg, _ := envelopeRegistry(t, func(w http.ResponseWriter, r *http.Request) {})
	dir := t.TempDir()
	store, err := envelope.NewStore(dir, 3600, 65536)
	require.NoError(t, err)
	env := filteredEnvelope(t, "durable row")
	require.NoError(t, store.Ingest(env))
	require.NoError(t, store.Close())
	m.store, m.envelopeFilter = store, reg
	req, err := json.Marshal(DataRequestPayload{Topic: filteredTopic, Limit: 50})
	require.NoError(t, err)
	require.NoError(t, m.onDataRequest(peer.identity, peer.identityPK, req))
	require.Empty(t, received, "a closed durable iterator must not appear as an empty successful page")

	reopened, err := envelope.NewStore(dir, 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	m.store = reopened
	require.NoError(t, m.onDataRequest(peer.identity, peer.identityPK, req))
	want, err := Encode(MsgDataResponse, DataResponsePayload{Topic: filteredTopic, Envelopes: []*envelope.Envelope{env}})
	require.NoError(t, err)
	select {
	case raw := <-received:
		require.Equal(t, string(want), string(raw))
	case <-time.After(time.Second):
		t.Fatal("responder did not complete the retried read")
	}
}

package gossip

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// NARROW: a frame read on a socket that is no longer the identity's mapped
// connection, live or catch-up, never reaches the side-car or the store,
// and schedules no recovery.
func TestDetachedSocketFrameNeverReachesFilter(t *testing.T) {
	for _, kind := range []string{"live", "page"} {
		t.Run(kind, func(t *testing.T) {
			for _, admitted := range []bool{true, false} {
				m, _, _ := envelopePeerHarness(t)
				m.envelopeFilter = newFilterRegistry(t, 32, func(string, http.ResponseWriter) {
					t.Error("a frame from a detached socket must not reach the side-car")
				})
				store := withStore(t, m)
				_, departed, _ := envelopePeerHarness(t)
				mp := &MeshPeer{Peer: departed.peer, IdentityPK: departed.identityPK, admitted: admitted}
				env := filteredEnvelope(t, "decoded before detach")
				frame, err := Encode(MsgData, env)
				if kind == "page" {
					frame, err = Encode(MsgDataResponse, DataResponsePayload{Topic: filteredTopic, Envelopes: []*envelope.Envelope{env}})
				}
				require.NoError(t, err)
				err = m.handlePeerMessage(t.Context(), mp, nil, departed.identityPK, frame)
				require.ErrorIs(t, err, errDuplicateConnection)
				require.Zero(t, store.CountDurable())
				require.Empty(t, m.envelopeReconnects.pending)
			}
		})
	}
}

// NARROW: a replacement binding never receives a body refused by the
// previous binding, and the topic is recovered once the replacement's
// health probe passes.
func TestReplacedBindingNeverSeesRefusedMeshBody(t *testing.T) {
	const marker = "refused under the first binding"
	reg := sidecar.New(t.TempDir(), nil)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler) // unreachable: the outage the replacement recovers
	}))
	t.Cleanup(first.Close)
	var leaked atomic.Bool
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		leaked.Store(leaked.Load() || strings.Contains(string(body), marker))
		_, _ = io.WriteString(w, `{"admit":true}`)
	}))
	t.Cleanup(second.Close)
	entry := sidecar.DefaultEntry("first", first.URL)
	entry.EnvelopeTopics = []string{filteredTopic}
	require.NoError(t, reg.Add(entry))

	scene := newSteadyStateScenario(t, "open")
	scene.manager.envelopeFilter = reg
	env := filteredEnvelope(t, marker)
	env.Private = true
	env.Sign(signingKey(t))
	frame, err := Encode(MsgData, env)
	require.NoError(t, err)
	require.NoError(t, scene.manager.handleMessage(scene.sourceID, scene.sourceKey.PubKey(), frame))
	require.Zero(t, scene.store.CountDurable())

	require.NoError(t, reg.Remove("first"))
	entry = sidecar.DefaultEntry("second", second.URL)
	entry.EnvelopeTopics = []string{filteredTopic}
	require.NoError(t, reg.Add(entry))
	recovered := make(chan string, 4)
	ctx, cancel := context.WithCancel(t.Context())
	done, probing := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); reg.RunEnvelopeRecovery(ctx, func(topic string) { recovered <- topic }) }()
	go func() { defer close(probing); reg.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; <-probing })
	select {
	case topic := <-recovered:
		require.Equal(t, filteredTopic, topic, "the topic is recovered through the new binding")
	case <-time.After(5 * time.Second):
		t.Fatal("the recovery mark was lost with the old binding")
	}
	require.False(t, leaked.Load(), "the new binding received the previous binding's refused body")
}

// NARROW: for a bound topic an individual row or origin read failure is a
// fault, not a short or empty final page. Unbound topics keep base behaviour.
func TestBoundCatchUpRowAndOriginReadFaults(t *testing.T) {
	for _, stage := range []string{"row", "origin"} {
		t.Run(stage, func(t *testing.T) {
			m, peer, received := envelopePeerHarness(t)
			store := withStore(t, m)
			m.envelopeFilter = newFilterRegistry(t, 32, admitTrue)
			bound := filteredEnvelope(t, "bound row")
			require.NoError(t, store.Ingest(bound))
			unbound := &envelope.Envelope{Type: "data", Topic: "topic:open", Payload: "open row", Timestamp: time.Now().Unix(), TTL: 60, Durable: true}
			unbound.Sign(signingKey(t))
			require.NoError(t, store.Ingest(unbound))
			ask := func(topic string) (DataResponsePayload, bool) {
				req, err := json.Marshal(DataRequestPayload{Topic: topic, Limit: 50})
				require.NoError(t, err)
				require.NoError(t, m.onDataRequest(peer.identity, peer.identityPK, req))
				select {
				case raw := <-received:
					msg, err := Decode(raw)
					require.NoError(t, err)
					var resp DataResponsePayload
					require.NoError(t, json.Unmarshal(msg.Data, &resp))
					return resp, true
				case <-time.After(300 * time.Millisecond):
					return DataResponsePayload{}, false
				}
			}
			envelope.SetGossipReadFaultForTest(stage, errors.New("injected read fault"))
			_, answered := ask(filteredTopic)
			require.False(t, answered, "a bound responder withholds a page it could not read")
			resp, answered := ask("topic:open")
			require.True(t, answered, "an unbound reply keeps the base response")
			require.Equal(t, "topic:open", resp.Topic)
			envelope.SetGossipReadFaultForTest(stage, nil)
			resp, answered = ask(filteredTopic)
			require.True(t, answered)
			require.Len(t, resp.Envelopes, 1)
			require.Equal(t, bound.Key(), resp.Envelopes[0].Key())
		})
	}
}

func signingKey(t *testing.T) *ec.PrivateKey {
	t.Helper()
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	return key
}

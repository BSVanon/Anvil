package gossip

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

// recoveryScene is a manager with a fake recovery clock.
type recoveryScene struct {
	m        *Manager
	localKey *ec.PrivateKey
	clock    time.Time
}

func newRecoveryScene(t *testing.T, classes []PeerClass) *recoveryScene {
	t.Helper()
	localKey, err := ec.NewPrivateKey()
	require.NoError(t, err)
	s := &recoveryScene{localKey: localKey, clock: time.Unix(1_800_000_000, 0)}
	s.m = NewManager(ManagerConfig{IdentityKey: localKey, Classes: classes})
	t.Cleanup(s.m.Stop)
	s.m.envelopeReconnects.now = func() time.Time { return s.clock }
	return s
}

func (s *recoveryScene) connect(t *testing.T, remote *ec.PrivateKey) testSocket {
	t.Helper()
	return connectTestSocket(t, s.m, s.localKey, remote, s.clock)
}

func reconnected(socket testSocket) bool {
	return socket.mesh.closed && socket.mesh.closeReason == envelopeRecoveryReason
}

// Item 1: a recovery reconnects each eligible connected peer once, several
// topics' recoveries coalesce, and the next reconnect of a peer waits for
// envelopeRecoveryInterval without being dropped.
func TestEnvelopeRecoveryReconnectsEligiblePeersAtMostOncePerInterval(t *testing.T) {
	const second = "app:second"
	classKey, otherKey := signingKey(t), signingKey(t)
	classID := keyIdentity(classKey)
	s := newRecoveryScene(t, []PeerClass{{
		Name: "class", Peers: []string{classID}, ReceiveTopics: []string{"topic:"},
		SendTopics: []string{"topic:"}, Exposure: "public", RatePerSec: 100, RateBurst: 100,
	}})
	reg := newTopicFilterRegistry(t, "app:bound", 32, admitTrue)
	entry, ok := reg.Get("filter")
	require.True(t, ok)
	entry.EnvelopeTopics = []string{"app:bound", second}
	require.NoError(t, reg.Set(entry))
	s.m.envelopeFilter = reg
	class, other := s.connect(t, classKey), s.connect(t, otherKey)

	s.m.RecoverEnvelopeTopic("app:bound")
	s.m.RecoverEnvelopeTopic(second)
	s.m.RecoverEnvelopeTopic("app:unbound") // no filter: nothing to recover
	s.m.envelopeReconnectTick()
	require.True(t, reconnected(other), "the eligible peer is reconnected")
	require.False(t, class.mesh.closed, "a class peer the topic cannot reach is left alone")
	s.m.envelopeReconnectTick()
	require.Empty(t, s.m.envelopeReconnects.pending, "both topics were served by one reconnect")

	s.clock = s.clock.Add(time.Second)
	redialled := s.connect(t, otherKey)
	s.clock = s.clock.Add(time.Minute)
	s.m.RecoverEnvelopeTopic("app:bound")
	s.m.envelopeReconnectTick()
	require.False(t, redialled.mesh.closed, "at most one recovery reconnect per interval")
	s.clock = s.clock.Add(envelopeRecoveryInterval - time.Minute - time.Second)
	s.m.envelopeReconnectTick()
	require.True(t, reconnected(redialled), "the coalesced recovery is kept until the interval passes")

	// A peer that reconnected on its own after the mark already caught up.
	s.clock = s.clock.Add(time.Second)
	again := s.connect(t, otherKey)
	s.m.RecoverEnvelopeTopic("app:bound")
	s.clock = s.clock.Add(time.Second)
	fresh := s.connect(t, otherKey)
	s.clock = s.clock.Add(2 * envelopeRecoveryInterval)
	s.m.envelopeReconnectTick()
	require.False(t, again.mesh.closed || fresh.mesh.closed, "a newer connection already ran its catch-up")
	require.Empty(t, s.m.envelopeReconnects.pending)
}

// Review B1: a responder that silently drops catch-up requests cannot wedge
// recovery. Nothing is matched to requests; the reconnect walks afresh.
func TestDroppedCatchUpRequestsDoNotBlockRecovery(t *testing.T) {
	s := newRecoveryScene(t, nil)
	reg := newFilterRegistry(t, 32, admitTrue)
	s.m.envelopeFilter = reg
	store := withStore(t, s.m)
	peerKey := signingKey(t)
	rows := filteredRows(t, "R1", "R2", "R3", "R4")

	first := s.connect(t, peerKey)
	s.m.requestCatchUp(first.target.peer, first.target.identity)
	_, sent := readRequest(t, first.received, time.Second)
	require.True(t, sent)
	// The responder drops it, and a further recovery is due.
	s.m.RecoverEnvelopeTopic(filteredTopic)
	s.m.envelopeReconnectTick()
	require.True(t, reconnected(first))

	s.clock = s.clock.Add(time.Second)
	second := s.connect(t, peerKey)
	s.m.requestCatchUp(second.target.peer, second.target.identity)
	require.Equal(t, len(rows), serveCatchUp(t, s.m, second, rows, 1, 300*time.Millisecond))
	require.Equal(t, len(rows), store.CountDurable(), "every row the peer holds is recovered")
}

// Item 3: rows refused because the filter's decision slots are full are not
// lost. The peer is reconnected once capacity frees, and its catch-up runs.
func TestEnvelopeCapacityRefusalRecoveredByReconnect(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	reg := newFilterRegistry(t, 1, func(payload string, w http.ResponseWriter) {
		if payload == "hold" {
			close(started)
			<-release
		}
		admitTrue(payload, w)
	})
	unblocked := false
	unblock := func() {
		if !unblocked {
			unblocked = true
			close(release)
		}
	}
	t.Cleanup(unblock)
	s := newRecoveryScene(t, nil)
	s.m.envelopeFilter = reg
	store := withStore(t, s.m)
	peerKey := signingKey(t)
	rows := filteredRows(t, "B1", "B2", "B3")
	socket := s.connect(t, peerKey)

	held := filteredEnvelope(t, "hold")
	done := make(chan error, 1)
	go func() { done <- reg.AdmitEnvelope(context.Background(), filteredTopic, held.MarshalForFilter) }()
	<-started
	deliverPage(t, s.m, socket.target, DataResponsePayload{Topic: filteredTopic, Envelopes: rows[:2]})
	live, err := Encode(MsgData, rows[2])
	require.NoError(t, err)
	require.NoError(t, s.m.handleMessage(socket.target.identity, socket.target.identityPK, live))
	require.Zero(t, store.CountDurable())
	s.m.envelopeReconnectTick()
	require.False(t, socket.mesh.closed, "the reconnect waits for a free decision slot")

	unblock()
	require.NoError(t, <-done)
	s.m.envelopeReconnectTick()
	require.True(t, reconnected(socket))
	s.clock = s.clock.Add(time.Second)
	redialled := s.connect(t, peerKey)
	s.m.requestCatchUp(redialled.target.peer, redialled.target.identity)
	serveCatchUp(t, s.m, redialled, rows, 2, 300*time.Millisecond)
	require.Equal(t, len(rows), store.CountDurable(), "no row the peer holds is lost for good")
	for _, row := range rows {
		require.Equal(t, 1, reg.count(row.Payload), "a busy refusal asked nothing")
	}
}

// Item 6: an envelope too large for the filter request is dropped for good:
// nothing is asked and no recovery is scheduled.
func TestOversizeMeshEnvelopeIsDropped(t *testing.T) {
	s := newRecoveryScene(t, nil)
	reg := newFilterRegistry(t, 32, admitTrue)
	s.m.envelopeFilter = reg
	store := withStore(t, s.m)
	socket := s.connect(t, signingKey(t))
	payload := strings.Repeat("<", envelope.FilterRequestLimit/5)
	env := &envelope.Envelope{Type: "data", Topic: filteredTopic, Payload: payload, Timestamp: time.Now().Unix(), TTL: 60, Durable: true}
	env.Sign(signingKey(t))
	require.False(t, env.FitsFilterRequest())
	frame, err := Encode(MsgData, env)
	require.NoError(t, err)
	require.NoError(t, s.m.handleMessage(socket.target.identity, socket.target.identityPK, frame))
	deliverPage(t, s.m, socket.target, DataResponsePayload{Topic: filteredTopic, Envelopes: []*envelope.Envelope{env}})
	require.Zero(t, store.CountDurable())
	require.Zero(t, reg.count(payload))
	require.Empty(t, s.m.envelopeReconnects.pending)
}

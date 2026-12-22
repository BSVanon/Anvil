package gossip

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestUnboundEnvelopeWireAndStoredBytes(t *testing.T) {
	m, target, wire := newFloorWriterHarness(t, false)
	m.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	m.interests[target.identity] = []string{"parity"}
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	m.store = store
	m.catchUpTopics = []string{"parity"}
	m.requestCatchUp(target.peer, target.identity)
	head, err := Encode(MsgDataRequest, DataRequestPayload{Topic: "parity", Limit: 50})
	require.NoError(t, err)
	read := func(want []byte) []byte {
		t.Helper()
		select {
		case got := <-wire:
			require.Equal(t, string(want), string(got))
			return got
		default:
			t.Fatal("wire frame absent")
			return nil
		}
	}
	trace := sha256.New()
	trace.Write(read(head))

	key, _ := ec.PrivateKeyFromBytes(bytes.Repeat([]byte{1}, 32))
	env := &envelope.Envelope{Type: "data", Topic: "parity:sample", Payload: "stored and forwarded", Durable: true, Timestamp: 1700000000}
	env.Sign(key)
	body, err := env.Marshal()
	require.NoError(t, err)
	_, err = m.onDataAfterClassRate("source", body, true)
	require.NoError(t, err)
	live, err := Encode(MsgData, env)
	require.NoError(t, err)
	trace.Write(read(live))

	req, err := json.Marshal(DataRequestPayload{Topic: "parity", Limit: 50})
	require.NoError(t, err)
	require.NoError(t, m.onDataRequest(target.identity, target.identityPK, req))
	answer, err := Encode(MsgDataResponse, DataResponsePayload{Topic: "parity", Envelopes: []*envelope.Envelope{env}})
	require.NoError(t, err)
	trace.Write(read(answer))

	c := envelope.CursorFor(env)
	page, err := json.Marshal(DataResponsePayload{Topic: "parity", Envelopes: []*envelope.Envelope{env}, HasMore: true, NextCursor: &c})
	require.NoError(t, err)
	require.NoError(t, m.onDataResponse(target.identity, target.identityPK, page))
	next, err := Encode(MsgDataRequest, DataRequestPayload{Topic: "parity", Since: c.Timestamp, Limit: 100, Cursor: &c})
	require.NoError(t, err)
	trace.Write(read(next))
	stored, err := store.QueryGossipTopicPrefix("parity", 50, envelope.PageCursor{}, false, true)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	marshaled, err := stored[0].Marshal()
	require.NoError(t, err)
	require.Equal(t, string(body), string(marshaled))
	trace.Write(marshaled)
	t.Logf("wire and store SHA-256 %x", trace.Sum(nil))
}

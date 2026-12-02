package gossip

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestOpenCatchUpUsesPublicOriginIndexBeforeItsWorkBound(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key, _ := ec.NewPrivateKey()
	makeEnvelope := func(payload string, timestamp int64) *envelope.Envelope {
		env := &envelope.Envelope{
			Type: "data", Topic: "topic:item", Payload: payload,
			TTL: 3600, Timestamp: timestamp,
		}
		env.Sign(key)
		return env
	}
	public := makeEnvelope("public", 1)
	if err := store.IngestFrom(public, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	for i := int64(2); i <= 6466; i++ {
		if err := store.IngestFrom(makeEnvelope(fmt.Sprintf("protected-%d", i), i), envelope.MemberOrigin()); err != nil {
			t.Fatal(err)
		}
	}

	manager := NewManager(ManagerConfig{Store: store})
	page, continuation := manager.queryCatchUpPage("topic", 100, envelope.PageCursor{}, "open-peer")
	if len(page) != 1 || page[0].Payload != public.Payload || continuation != nil {
		t.Fatalf("first response = %d envelopes, continuation=%+v; want public envelope and no continuation", len(page), continuation)
	}
}

func TestOpenCatchUpResponseMatchesBaseBytes(t *testing.T) {
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key, _ := ec.NewPrivateKey()
	public := &envelope.Envelope{Type: "data", Topic: "topic:item", Payload: "public", TTL: 3600, Timestamp: 1}
	public.Sign(key)
	if err := store.IngestFrom(public, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	for i := int64(2); i <= 6466; i++ {
		hidden := &envelope.Envelope{Type: "data", Topic: "topic:item", Payload: fmt.Sprintf("protected-%d", i), TTL: 3600, Timestamp: i}
		hidden.Sign(key)
		if err := store.IngestFrom(hidden, envelope.MemberOrigin()); err != nil {
			t.Fatal(err)
		}
	}

	manager, target, received := newFloorWriterHarness(t, false)
	manager.store = store
	manager.peers[target.identity] = &MeshPeer{Peer: target.peer, IdentityPK: target.identityPK, admitted: true}
	request, _ := json.Marshal(DataRequestPayload{Topic: "topic", Limit: 100})
	if err := manager.onDataRequest(target.identity, target.identityPK, request); err != nil {
		t.Fatal(err)
	}
	var got []byte
	select {
	case got = <-received:
	case <-time.After(time.Second):
		t.Fatal("catch-up response was not sent")
	}
	want, err := Encode(MsgDataResponse, DataResponsePayload{Topic: "topic", Envelopes: []*envelope.Envelope{public}})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("catch-up response differs from base\n got: %s\nwant: %s", got, want)
	}
}

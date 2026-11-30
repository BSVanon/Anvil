package gossip

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestClassCatchUpContinuesOnlyRequestedTopicAfterAcceptedEnvelope(t *testing.T) {
	fixture := newClassSendFixture(t)
	fixture.manager.requestCatchUp(fixture.localPeer, fixture.classID)
	select {
	case payload := <-fixture.received:
		message, err := Decode(payload)
		if err != nil || message.Type != MsgDataRequest {
			t.Fatalf("initial class catch-up control = %s, %v", message.Type, err)
		}
	default:
		t.Fatal("class catch-up request was not recorded")
	}
	if len(fixture.manager.classCatchUp) != 1 {
		t.Fatalf("class catch-up state = %d, want configured peer/topic pair only", len(fixture.manager.classCatchUp))
	}

	accepted := &envelope.Envelope{Type: "data", Topic: "allowed:item", Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
	accepted.Sign(fixture.classKey)
	unrequested, _ := json.Marshal(DataResponsePayload{Topic: "attacker-topic", Envelopes: []*envelope.Envelope{accepted}, HasMore: true})
	if err := fixture.manager.onDataResponse(fixture.classID, fixture.classKey.PubKey(), unrequested); err != nil {
		t.Fatal(err)
	}
	if len(fixture.manager.catchUpRounds) != 0 {
		t.Fatalf("unrequested response grew catch-up state: %+v", fixture.manager.catchUpRounds)
	}

	offTopic := &envelope.Envelope{Type: "data", Topic: "other:item", Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix() + 1}
	offTopic.Sign(fixture.classKey)
	dropped, _ := json.Marshal(DataResponsePayload{Topic: "allowed:", Envelopes: []*envelope.Envelope{offTopic}, HasMore: true})
	if err := fixture.manager.onDataResponse(fixture.classID, fixture.classKey.PubKey(), dropped); err != nil {
		t.Fatal(err)
	}
	if len(fixture.manager.catchUpRounds) != 0 {
		t.Fatalf("off-topic response continued catch-up: %+v", fixture.manager.catchUpRounds)
	}

	continued, _ := json.Marshal(DataResponsePayload{Topic: "allowed:", Envelopes: []*envelope.Envelope{accepted}, HasMore: true})
	if err := fixture.manager.onDataResponse(fixture.classID, fixture.classKey.PubKey(), continued); err != nil {
		t.Fatal(err)
	}
	if rounds := fixture.manager.catchUpRounds[classCatchUpKey(fixture.classID, "allowed:")]; rounds != 1 {
		t.Fatalf("accepted requested response rounds = %d, want 1", rounds)
	}
	select {
	case payload := <-fixture.received:
		message, err := Decode(payload)
		if err != nil || message.Type != MsgDataRequest {
			t.Fatalf("continuation control = %s, %v", message.Type, err)
		}
	default:
		t.Fatal("accepted requested response did not send continuation")
	}

	delete(fixture.manager.peers, fixture.classID)
	fixture.manager.clearPeerRateIfDisconnected(fixture.classID)
	if len(fixture.manager.classCatchUp) != 0 || len(fixture.manager.catchUpRounds) != 0 {
		t.Fatalf("disconnect retained class catch-up state: requested=%v rounds=%v", fixture.manager.classCatchUp, fixture.manager.catchUpRounds)
	}
}

package gossip

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// forwardFloorPair connects open co-homes B and D under one record that also
// names a simulated home A, with the record floor given, and counts the
// frames B writes. D is an unclassified peer on an open mesh, so it is a
// public destination for B.
func forwardFloorPair(t *testing.T, recordFloor envelope.EgressFloor) (b, d *bh2HomeNode, sourceID string,
	record messaging.PrivateHomeRecord, frames *homeFrameCounter,
) {
	t.Helper()
	keys := backupHomeKeys(t, 4)
	b = newBH2HomeNode(t, 1, keys)
	d = newBH2HomeNode(t, 2, keys)
	sourceID = hex.EncodeToString(keys[0].PubKey().Compressed())
	record = signedExpiringHomeRecord(t, keys[3], sortedHomes(sourceID, b.identity, d.identity),
		time.Now(), time.Now().Add(time.Hour))
	record.EgressFloor = recordFloor
	frames = countHomeFrames(b.manager)
	connectBH2Pair(t, b, d, record)
	waitForHomeVersion(t, b.manager, d.identity, privateHomeCopyAckVersion)
	return b, d, sourceID, record, frames
}

func deliverSetupFrom(t *testing.T, b *bh2HomeNode, sourceID string, setup capbox.HomeSetupCopy,
	wireFloor envelope.EgressFloor,
) {
	t.Helper()
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: wireFloor})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyQueueSetup, Data: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.manager.onHomeCopy(sourceID, payload); err != nil {
		t.Fatal(err)
	}
}

func assertNoForwardToOpenHome(t *testing.T, b, d *bh2HomeNode, record messaging.PrivateHomeRecord,
	frames *homeFrameCounter,
) {
	t.Helper()
	queues, err := b.boxes.List(record.Member)
	if err != nil || len(queues) != 1 {
		t.Fatalf("the receiving home holds queues %+v err=%v, want one", queues, err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := frames.count(d.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("protected setup forwarded to the open co-home in %d frames, want 0", got)
	}
	if got := homeCopyDebtItems(b.manager, d.identity); got != 0 {
		t.Fatalf("debt items recorded for the open co-home = %d, want 0", got)
	}
	if queues, err := d.boxes.List(record.Member); err != nil || len(queues) != 0 {
		t.Fatalf("the open co-home holds queues %+v err=%v, want none", queues, err)
	}
}

// D9 (F8): a forwarded copy is held to the stored floor. Version 1 of a setup
// arrives protected and version 2 of the same setup arrives public; the home
// stores version 2 protected (the stored floor merges) and must forward it at
// that floor, so an open co-home gets nothing.
func TestForwardUsesStoredFloor(t *testing.T) {
	b, d, sourceID, record, frames := forwardFloorPair(t, envelope.EgressPublicOK)
	setup := liveQueueSetup(t, record.Member)
	deliverSetupFrom(t, b, sourceID, setup, envelope.EgressMembersOnly)
	setup.Version++
	setup.MaxMessages-- // a valid mutation: the default is the cap
	deliverSetupFrom(t, b, sourceID, setup, envelope.EgressPublicOK)
	assertNoForwardToOpenHome(t, b, d, record, frames)
}

// D9 (F8): a forwarded copy is also held to the current record's floor, the
// rule direct sends and catch-up apply. The record is protected while the
// setup arrives public, so the forward to an open co-home is withheld.
func TestForwardUsesRecordFloor(t *testing.T) {
	b, d, sourceID, record, frames := forwardFloorPair(t, envelope.EgressMembersOnly)
	deliverSetupFrom(t, b, sourceID, liveQueueSetup(t, record.Member), envelope.EgressPublicOK)
	assertNoForwardToOpenHome(t, b, d, record, frames)
}

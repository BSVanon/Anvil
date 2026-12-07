package gossip

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// F1: a co-home that owes debt but is disconnected gets no re-arming retry
// timer. The first timer ends; the reconnect catch-up arms the next.
func TestDisconnectedCoHomeDebtHoldsNoRetryTimer(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	node := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	const retryBase = 10 * time.Millisecond
	node.manager.homeCopyAck.retryBase = retryBase
	gone := hex.EncodeToString(keys[1].PubKey().Compressed()) // never connected
	node.manager.homeCopyAck.mu.Lock()
	node.manager.homeCopyAck.peers = map[string]*homeCopyPeerDebt{
		gone: {items: map[string]homeCopyDebt{"owed": {owner: gone, family: HomeCopyQueueSetup, key: "box"}}},
	}
	node.manager.homeCopyAck.mu.Unlock()
	node.manager.scheduleHomeCopyRetry(gone)

	waitForMesh(t, 5*time.Second, func() bool {
		node.manager.homeCopyAck.mu.Lock()
		defer node.manager.homeCopyAck.mu.Unlock()
		return !node.manager.homeCopyAck.peers[gone].scheduled
	})
	time.Sleep(10 * retryBase)
	node.manager.homeCopyAck.mu.Lock()
	defer node.manager.homeCopyAck.mu.Unlock()
	peer := node.manager.homeCopyAck.peers[gone]
	if peer == nil || !peer.owes() {
		t.Fatal("the debt of a disconnected co-home was dropped; it must stay for the reconnect catch-up")
	}
	if peer.scheduled || peer.backoff != retryBase {
		t.Fatalf("timer re-armed for a disconnected co-home: scheduled=%t backoff=%s, want idle at %s",
			peer.scheduled, peer.backoff, retryBase)
	}
}

// F2: an item whose frame exceeds the 2 MiB cap can never be sent, so the
// catch-up must not record it as owed (it would be re-produced and retried
// every hour for ever).
func TestOversizedCatchUpItemIsNeverOwed(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	// A body of quotes is 1 MiB raw and 2 MiB once JSON-escaped in the frame.
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "oversized", Sender: hex.EncodeToString(keys[0].PubKey().Compressed()), Recipient: record.Member,
		MessageBox: "inbox", Body: strings.Repeat(`"`, messaging.MaxMessageBodyBytes), Timestamp: time.Now().Unix(),
	}, AttestedBy: "local", EgressFloor: envelope.EgressPublicOK}
	if stored, err := source.store.DeliverHomeMessageCopy(copy); err != nil || !stored {
		t.Fatalf("seed the oversized message: stored=%t err=%v", stored, err)
	}
	frames := countHomeFrames(source.manager)
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForMesh(t, 5*time.Second, func() bool {
		return frames.count(target.identity, bareHomeStatus) > 0 && homeWorkersIdle(source.manager)
	})
	if got := frames.count(target.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("an oversized frame was sent (%d home_copy frames)", got)
	}
	if got := homeCopyDebtItems(source.manager, target.identity); got != 0 {
		t.Fatalf("debt items recorded for an item that can never be sent = %d, want 0", got)
	}
}

// ackCapture records the acknowledgement items a manager writes.
type ackCapture struct {
	mu    sync.Mutex
	items []HomeCopyAckItem
}

func captureAcks(manager *Manager) *ackCapture {
	capture := &ackCapture{}
	manager.applicationWriteHook = func(_ string, _ sendPath, payload []byte) {
		message, err := Decode(payload)
		if err != nil || message.Type != MsgHomeCopyAck {
			return
		}
		var acks HomeCopyAckPayload
		if json.Unmarshal(message.Data, &acks) == nil {
			capture.mu.Lock()
			capture.items = append(capture.items, acks.Items...)
			capture.mu.Unlock()
		}
	}
	return capture
}

func (c *ackCapture) applied(id string) (applied, seen bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, item := range c.items {
		if item.ID == id {
			return item.Applied, true
		}
	}
	return false, false
}

// F4: a setup copy the creation-time horizon refuses is not acknowledged as
// applied, so the sender keeps it owed and the owner's other homes hold it.
// A fresh copy is still acknowledged as applied.
func TestHorizonRefusedSetupCopyIsNotAcknowledgedApplied(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	var clockMu sync.Mutex
	now := time.Now().Add(-10 * time.Hour)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{MaxBoxesPerOwner: 2, Now: clock},
		capbox.FeedOptions{MaxFeedsPerOwner: 1})
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	owner := record.Member

	// Four create-delete-retire cycles (the retired list holds 3) drop the oldest retired entry and
	// raise the owner's horizon to its creation time.
	var stale capbox.HomeSetupCopy
	for cycle := range 4 {
		clockMu.Lock()
		now = now.Add(time.Hour)
		clockMu.Unlock()
		queue, _, err := target.boxes.Create(owner, capbox.QueueOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if cycle == 0 {
			if err := target.boxes.ForEachHomeSetup(owner, func(copy capbox.HomeSetupCopy) error {
				if copy.ID == queue.ID && !copy.Deleted {
					stale = copy
				}
				return nil
			}); err != nil || stale.ID == "" {
				t.Fatalf("no snapshot of the first box: err=%v", err)
			}
		}
		if err := target.boxes.Revoke(owner, queue.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := target.boxes.List(owner); err != nil {
			t.Fatal(err)
		}
		if err := target.boxes.SetHomeSetupDeleteHomes(owner, queue.ID, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	acks := captureAcks(target.manager)
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)

	frame := func(setup capbox.HomeSetupCopy) ([]byte, string) {
		raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: envelope.EgressPublicOK})
		if err != nil {
			t.Fatal(err)
		}
		item := HomeCopyItem{Family: HomeCopyQueueSetup, Data: raw}
		prepareHomeCopyItem(&item)
		payload, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{item}})
		if err != nil {
			t.Fatal(err)
		}
		return payload, item.ID
	}
	staleFrame, staleID := frame(stale)
	if err := target.manager.onHomeCopy(source.identity, staleFrame); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool { _, seen := acks.applied(staleID); return seen })
	if applied, _ := acks.applied(staleID); applied {
		t.Fatal("a copy the horizon refused was acknowledged as applied")
	}
	if queueHeld(t, target.boxes, owner, stale.ID) {
		t.Fatal("the horizon-refused box was stored")
	}

	freshFrame, freshID := mintQueueSetupFrameItem(t, owner)
	if err := target.manager.onHomeCopy(source.identity, freshFrame); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool { _, seen := acks.applied(freshID); return seen })
	if applied, _ := acks.applied(freshID); !applied {
		t.Fatal("a fresh copy above the horizon was not acknowledged as applied")
	}
}

// mintQueueSetupFrameItem is mintQueueSetupFrame with the item ID its ack
// carries.
func mintQueueSetupFrameItem(t *testing.T, owner string) ([]byte, string) {
	t.Helper()
	setup := liveQueueSetup(t, owner)
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: envelope.EgressPublicOK})
	if err != nil {
		t.Fatal(err)
	}
	item := HomeCopyItem{Family: HomeCopyQueueSetup, Data: raw}
	prepareHomeCopyItem(&item)
	payload, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{item}})
	if err != nil {
		t.Fatal(err)
	}
	return payload, item.ID
}

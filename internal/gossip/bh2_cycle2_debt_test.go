package gossip

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// homeSetupItem builds the setup copy item for box id at its current stored
// version, as a catch-up would send it.
func homeSetupItem(t *testing.T, boxes *capbox.Store, owner, id string) (HomeCopyItem, uint64) {
	t.Helper()
	var item HomeCopyItem
	var version uint64
	err := boxes.ForEachHomeSetup(owner, func(copy capbox.HomeSetupCopy) error {
		if copy.ID != id {
			return nil
		}
		raw, err := json.Marshal(homeSetupWire{Setup: copy, EgressFloor: copy.EgressFloor})
		if err != nil {
			return err
		}
		item, version = HomeCopyItem{Family: HomeCopyQueueSetup, Data: raw}, copy.Version
		return nil
	})
	if err != nil || version == 0 {
		t.Fatalf("setup copy for %s: version=%d err=%v", id, version, err)
	}
	return item, version
}

// D7: a lost acknowledgement for an item that is later superseded leaves no
// debt after the next catch-up, and no retry catch-up keeps running.
func TestSupersededItemDebtIsDroppedByNextCatchUp(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	const retryBase = 20 * time.Millisecond
	source.manager.homeCopyAck.retryBase = retryBase
	target.manager.homeCopyAck.retryBase = retryBase
	sourceFrames := countHomeFrames(source.manager)
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)

	queue, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := homeSetupItem(t, source.boxes, record.Member, queue.ID)
	rate := 7
	if _, err := source.boxes.Update(record.Member, queue.ID, capbox.QueueOptions{RatePerMinute: &rate}); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		var stored uint64
		_ = target.boxes.ForEachHomeSetup(record.Member, func(copy capbox.HomeSetupCopy) error {
			if copy.ID == queue.ID {
				stored = copy.Version
			}
			return nil
		})
		return stored == 2 && homeCopyDebtItems(source.manager, target.identity) == 0 &&
			homeWorkersIdle(source.manager) && homeWorkersIdle(target.manager)
	})

	// The acknowledgement of version 1 was lost: the source still owes it,
	// though no catch-up will ever produce version 1 again.
	source.manager.trackHomeCopy(target.identity, record.Member, envelope.EgressPublicOK, first)
	if homeCopyDebtItems(source.manager, target.identity) != 1 {
		t.Fatal("the superseded item was not recorded as owed")
	}
	waitForMesh(t, 5*time.Second, func() bool {
		return !source.manager.homeCopyAckForPeer(target.identity) && homeWorkersIdle(source.manager) &&
			!homePeerOwed(source.manager, target.identity)
	})
	before := sourceFrames.count(target.identity, bareHomeStatus)
	time.Sleep(30 * retryBase)
	if after := sourceFrames.count(target.identity, bareHomeStatus); after != before {
		t.Fatalf("catch-up passes after the superseded debt was dropped = %d, want 0", after-before)
	}
}

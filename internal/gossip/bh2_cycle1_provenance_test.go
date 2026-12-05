package gossip

import (
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestProtectedCapboxItemsStayProtectedAfterHomeRotation(t *testing.T) {
	manager, publicTarget, received := newFloorWriterHarness(t, false)
	sourceHome := backupHomeKeys(t, 1)[0]
	sourceID := hex.EncodeToString(sourceHome.PubKey().Compressed())
	owner := backupHomeKeys(t, 1)[0]
	ownerID := hex.EncodeToString(owner.PubKey().Compressed())

	messages, err := messaging.NewStore(filepath.Join(t.TempDir(), "messages"), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })
	registry := messaging.NewPrivateHomeStore(messages, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: manager.ownIdentity(),
	})
	copyTTL := int64(3600)
	manager.SetMsgStore(messages)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry, TargetedHomes: true, ForwardCopyTTLSeconds: &copyTTL})

	targetStore, err := capbox.Open(filepath.Join(t.TempDir(), "target-capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = targetStore.Close() })
	targetStore.SetFeeds(capbox.FeedOptions{})
	manager.SetCapboxStore(targetStore)

	initialHomes := []string{sourceID, manager.ownIdentity()}
	sort.Strings(initialHomes)
	base := time.Now()
	initial := signedExpiringHomeRecord(t, owner, initialHomes, base, base.Add(time.Hour))
	if err := registry.Apply(t.Context(), initial); err != nil {
		t.Fatal(err)
	}

	sourceStore, err := capbox.Open(filepath.Join(t.TempDir(), "source-capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sourceStore.Close() })
	sourceStore.SetFeeds(capbox.FeedOptions{})
	var events []capbox.HomeEvent
	sourceStore.SetHomeHook(func(event capbox.HomeEvent) { events = append(events, event) })
	feed, err := sourceStore.CreateFeed(ownerID, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sourceStore.PostToFeed(ownerID, feed.ID, []byte("kept opaque")); err != nil {
		t.Fatal(err)
	}
	deleted, err := sourceStore.PostToFeed(ownerID, feed.ID, []byte("deleted opaque"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sourceStore.DeleteFeedPost(ownerID, feed.ID, deleted.ID); err != nil {
		t.Fatal(err)
	}
	policy := manager.messagingPolicySnapshot()
	for _, event := range events {
		var item HomeCopyItem
		switch {
		case event.Setup != nil:
			raw, marshalErr := json.Marshal(homeSetupWire{Setup: *event.Setup, EgressFloor: envelope.EgressMembersOnly})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			item = HomeCopyItem{Family: HomeCopyFeedSetup, Data: raw}
		case event.Feed != nil:
			raw, marshalErr := json.Marshal(homeFeedWire{Feed: *event.Feed, EgressFloor: envelope.EgressMembersOnly})
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			item = HomeCopyItem{Family: HomeCopyFeedData, Data: raw}
		default:
			continue
		}
		if !manager.applyCapboxHomeCopy(policy, sourceID, item) {
			t.Fatalf("protected event was refused: %+v", event)
		}
	}

	rotatedHomes := []string{manager.ownIdentity(), publicTarget.identity}
	sort.Strings(rotatedHomes)
	rotated := signedExpiringHomeRecord(t, owner, rotatedHomes, base.Add(time.Second), base.Add(time.Hour))
	if err := registry.Apply(t.Context(), rotated); err != nil {
		t.Fatal(err)
	}
	if err := manager.announceCapboxHomeCopies(publicTarget, nil, rotated); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-received:
		t.Fatalf("stored protected setup/feed item reached public home: %x", frame)
	case <-time.After(100 * time.Millisecond):
	}
}

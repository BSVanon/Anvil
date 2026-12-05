package gossip

import (
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestNewHomeCopyForwardsToConnectedThirdHomeOnce(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	b := newBH2HomeNode(t, 1, keys)
	c := newBH2HomeNode(t, 2, keys)
	owner := keys[3]
	sourceID := hex.EncodeToString(keys[0].PubKey().Compressed())
	homes := []string{
		sourceID, b.identity, c.identity,
	}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, owner, homes, time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{b, c} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}

	forwarded := make(chan struct{}, 2)
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		message, err := Decode(payload)
		if identity == c.identity && err == nil && message.Type == MsgHomeCopy {
			forwarded <- struct{}{}
		}
	}
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, c.backupHomeMeshNode, serverB)
	waitForBackupPeerState(t, b.manager, c.identity, true)
	// Cycle 2 (D4): inject only once C's HomeStatus has arrived at B, instead
	// of racing the handshake; the handshake window has its own test.
	waitForHomeVersion(t, b.manager, c.identity, privateHomeCopyAckVersion)

	source, err := capbox.Open(t.TempDir(), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	var setup capbox.HomeSetupCopy
	source.SetHomeHook(func(event capbox.HomeEvent) {
		if event.Setup != nil {
			setup = *event.Setup
		}
	})
	if _, _, err := source.Create(record.Member, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: envelope.EgressPublicOK})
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
	select {
	case <-forwarded:
	case <-time.After(5 * time.Second):
		t.Fatal("new copy was not forwarded to the connected third home")
	}
	waitForMesh(t, 5*time.Second, func() bool {
		queues, err := c.boxes.List(record.Member)
		return err == nil && len(queues) == 1 && queues[0].ID == setup.ID
	})
	if queues, err := c.boxes.List(record.Member); err != nil || len(queues) != 1 || queues[0].ID != setup.ID {
		t.Fatalf("third-home queues = %+v err=%v", queues, err)
	}

	if err := b.manager.onHomeCopy(sourceID, payload); err != nil {
		t.Fatal(err)
	}
	select {
	case <-forwarded:
		t.Fatal("duplicate copy was forwarded")
	case <-time.After(100 * time.Millisecond):
	}
}

package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestBH1Cycle2ValidHomeCopyChargesRealReceivePath(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	fixedNow := time.Now()
	node.manager.homeRateNow = func() time.Time { return fixedNow }
	owner := backupHomeKeys(t, 1)[0]
	applyCycle2CopyClaim(t, node, owner, keys)
	admitCycle2CopySenders(node, keys[1:])
	frame, payloadBytes := cycle2HomeCopyFrame(t, keys[1], owner, "large", 512<<10, 1)
	sender := hex.EncodeToString(keys[1].PubKey().Compressed())
	if err := node.manager.handleMessage(sender, keys[1].PubKey(), frame); err != nil {
		t.Fatal(err)
	}
	node.manager.homeRateMu.Lock()
	remaining := node.manager.homeRates[sender].byteTokens
	node.manager.homeRateMu.Unlock()
	if want := float64(homeControlByteBurst - payloadBytes); remaining != want {
		t.Fatalf("valid receive-path frame tokens = %.0f, want %.0f", remaining, want)
	}
	messages, err := node.store.List(hex.EncodeToString(owner.PubKey().Compressed()), "inbox")
	if err != nil || len(messages) != 1 {
		t.Fatalf("large valid copy stored=%d err=%v", len(messages), err)
	}
}

func TestBH1Cycle2HomeCopyNodeByteLimitSpansTwoPeers(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	fixedNow := time.Now()
	node.manager.homeRateNow = func() time.Time { return fixedNow }
	owner := backupHomeKeys(t, 1)[0]
	applyCycle2CopyClaim(t, node, owner, keys)
	admitCycle2CopySenders(node, keys[1:])
	firstSender := hex.EncodeToString(keys[1].PubKey().Compressed())
	for batch := 0; batch < 2; batch++ {
		frame, _ := cycle2HomeCopyFrame(t, keys[1], owner, "first-"+string(rune('a'+batch)), 900<<10, 2)
		if err := node.manager.handleMessage(firstSender, keys[1].PubKey(), frame); err != nil {
			t.Fatal(err)
		}
	}
	secondFrame, _ := cycle2HomeCopyFrame(t, keys[2], owner, "second", 600<<10, 1)
	secondSender := hex.EncodeToString(keys[2].PubKey().Compressed())
	if err := node.manager.handleMessage(secondSender, keys[2].PubKey(), secondFrame); err != nil {
		t.Fatal(err)
	}
	messages, err := node.store.List(hex.EncodeToString(owner.PubKey().Compressed()), "inbox")
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.HasPrefix(message.MessageID, "second") {
			t.Fatal("second peer bypassed the node-wide home-copy byte limit")
		}
	}
	if len(messages) != 4 {
		t.Fatalf("stored copies = %d, want four from first peer", len(messages))
	}
}

func admitCycle2CopySenders(node *backupHomeMeshNode, keys []*ec.PrivateKey) {
	node.manager.mu.Lock()
	defer node.manager.mu.Unlock()
	for _, key := range keys {
		identity := hex.EncodeToString(key.PubKey().Compressed())
		node.manager.peers[identity] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true}
	}
}

func applyCycle2CopyClaim(t *testing.T, node *backupHomeMeshNode, owner *ec.PrivateKey, keys []*ec.PrivateKey) {
	t.Helper()
	homes := make([]string, len(keys))
	for i, key := range keys {
		homes[i] = hex.EncodeToString(key.PubKey().Compressed())
	}
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, owner, homes, time.Now().UnixMilli())
	if err := node.registry.Apply(context.Background(), record); err != nil {
		t.Fatal(err)
	}
}

func cycle2HomeCopyFrame(t *testing.T, sender, owner *ec.PrivateKey, prefix string, bodyBytes, count int) ([]byte, int) {
	t.Helper()
	items := make([]HomeCopyItem, count)
	for i := range items {
		copy := messaging.HomeMessageCopy{Message: messaging.Message{
			MessageID: prefix + "-" + string(rune('0'+i)), Sender: hex.EncodeToString(sender.PubKey().Compressed()),
			Recipient: hex.EncodeToString(owner.PubKey().Compressed()), MessageBox: "inbox",
			Body: strings.Repeat("x", bodyBytes), Timestamp: time.Now().Unix() + int64(i),
		}, AttestedBy: hex.EncodeToString(sender.PubKey().Compressed()), EgressFloor: envelope.EgressPublicOK}
		raw, err := json.Marshal(copy)
		if err != nil {
			t.Fatal(err)
		}
		items[i] = HomeCopyItem{Family: HomeCopyMessageBox, Data: raw}
	}
	frame, err := Encode(MsgHomeCopy, HomeCopyPayload{Items: items})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(frame)
	if err != nil {
		t.Fatal(err)
	}
	return frame, len(decoded.Data)
}

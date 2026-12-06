package gossip

import (
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func tollGossipReceipt() *messaging.TollReceipt {
	return &messaging.TollReceipt{
		TxID: strings.Repeat("cd", 32), Vout: 1, Satoshis: 30,
		DerivationPrefix: "cHJlZml4", DerivationSuffix: "c3VmZml4", SenderIdentityKey: "02" + strings.Repeat("22", 32),
	}
}

// A toll message the owner's home holds reaches the owner's other named home
// with its receipt, which that home lists; an acknowledgement made there
// finds the receipt before it deletes the primary's copy and the receipt.
func TestTollReceiptTravelsOnBackupHomeCopyAndAckFindsItFirst(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	a := newBackupHomeMeshNode(t, keys[0], 0)
	b := newBackupHomeMeshNode(t, keys[1], 0)
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a, serverB)

	owner := backupHomeKeys(t, 1)[0]
	record := applyBackupClaim(t, b, owner, []string{a.identity, b.identity})
	waitForPrivateHomeClaim(t, a.registry, record.Member)
	waitForPrivateHomeForwardTarget(t, b.manager, record.Member)

	a.manager.Stop()
	waitForBackupPeerState(t, b.manager, a.identity, false)
	sender := backupHomeKeys(t, 1)[0]
	message := &messaging.Message{
		MessageID: "toll-home-copy", Sender: hex.EncodeToString(sender.PubKey().Compressed()),
		Recipient: record.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	receipt := tollGossipReceipt()
	if _, err := b.store.SendWithToll(message, b.identity, receipt); err != nil {
		t.Fatal(err)
	}

	a.restartManager(t)
	connectBackupNode(t, a, serverB)
	stored := waitForPrivateHomeMessage(t, a.store, record.Member)
	if stored.Toll == nil || *stored.Toll != *receipt {
		t.Fatalf("backup home receipt = %+v, want %+v", stored.Toll, receipt)
	}
	listed, _ := a.store.List(record.Member, "inbox")
	if len(listed) != 1 || listed[0].Toll == nil || *listed[0].Toll != *receipt {
		t.Fatalf("backup home list = %+v", listed)
	}
	_, entries, err := a.store.AcknowledgeEntries(record.Member, []string{message.MessageID}, a.identity)
	if err != nil {
		t.Fatal(err)
	}
	a.manager.BroadcastHomeAck(record.Member, entries)
	waitForPrivateHomeAck(t, b.store, record.Member)
	if left, _ := b.store.List(record.Member, "inbox"); len(left) != 0 {
		t.Fatalf("primary kept the acknowledged message: %+v", left)
	}
}

// Every other message frame leaves the receipt out: the peer forward, the
// signed forward payload, and the frames a toll message sends to a peer that
// is not a named home.
func TestTollReceiptIsOnNoOtherMessageFrame(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	b := newBackupHomeMeshNode(t, keys[0], 0)
	c := newBackupHomeMeshNode(t, keys[1], 0)
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	var mu sync.Mutex
	var forwards, withToll int
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		mu.Lock()
		defer mu.Unlock()
		if identity == c.identity && strings.Contains(string(payload), `"msg_forward"`) {
			forwards++
			if strings.Contains(string(payload), `"toll":`) {
				withToll++
			}
		}
	}
	connectBackupNode(t, c, serverB)
	waitForBackupPeerState(t, b.manager, c.identity, true)

	owner := backupHomeKeys(t, 1)[0]
	message := &messaging.Message{
		MessageID: "toll-frames", Sender: hex.EncodeToString(keys[1].PubKey().Compressed()),
		Recipient: hex.EncodeToString(owner.PubKey().Compressed()), MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	if _, err := b.store.SendWithToll(message, b.identity, tollGossipReceipt()); err != nil {
		t.Fatal(err)
	}
	listed, err := b.store.List(message.Recipient, "inbox")
	if err != nil || len(listed) != 1 || listed[0].Toll == nil {
		t.Fatalf("toll message not stored: %+v %v", listed, err)
	}
	b.manager.ForwardMessage(&listed[0].Message)
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) {
		mu.Lock()
		n := forwards
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	signed, err := Encode(MsgForward, b.manager.signedForwardPayload(&listed[0].Message))
	if err != nil || strings.Contains(string(signed), `"toll":`) {
		t.Fatalf("signed forward carries the receipt: %s %v", signed, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if forwards == 0 || withToll != 0 {
		t.Fatalf("forward frames to a non-home peer = %d, with a toll field = %d", forwards, withToll)
	}
}

// A peer's forwarded message with a toll field is stored without it.
func TestPeerForwardedMessageWithTollFieldIsStoredWithoutIt(t *testing.T) {
	nodeA, _ := newID(t)
	_, aliceHex := newID(t)
	_, bobHex := newID(t)
	fwd := originAttest(t, nodeA, sampleMsg(aliceHex, bobHex))
	raw, _ := json.Marshal(fwd)
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	var inner map[string]json.RawMessage
	_ = json.Unmarshal(frame["message"], &inner)
	inner["toll"] = json.RawMessage(`{"txid":"` + strings.Repeat("ab", 32) + `","vout":0,"satoshis":9,"derivationPrefix":"cA==","derivationSuffix":"cA==","senderIdentityKey":"02` + strings.Repeat("11", 32) + `"}`)
	frame["message"], _ = json.Marshal(inner)
	forged, _ := json.Marshal(frame)

	mgr := NewManager(ManagerConfig{Logger: slog.Default()})
	ms, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 86400})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	mgr.SetMsgStore(ms)
	if err := mgr.onMsgForward("some-peer-node", forged); err != nil {
		t.Fatal(err)
	}
	got, err := ms.List(bobHex, "dex.swap")
	if err != nil || len(got) != 1 || got[0].Toll != nil {
		t.Fatalf("stored = %+v err=%v", got, err)
	}
}

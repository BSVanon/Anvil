package gossip

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBackupHomeRestartRebuildsExpiredClaimAcknowledgementDebt(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	base := time.Now().Truncate(time.Second)
	sourceNow := base
	source := newRestartDebtNode(t, keys[0], func() time.Time { return sourceNow })
	target := newRestartDebtNode(t, keys[1], func() time.Time { return base })
	homes := []string{source.identity, target.identity}
	sort.Strings(homes)
	record := signedExpiringHomeRecord(t, keys[2], homes, base, base.Add(2*time.Second))
	for _, node := range []*backupHomeMeshNode{source, target} {
		if err := node.registry.Apply(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	sender := hex.EncodeToString(keys[3].PubKey().Compressed())
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "bh2-expired-ack", Sender: sender, Recipient: record.Member,
		MessageBox: "queue:item", Body: "opaque", Timestamp: base.Unix(),
	}, AttestedBy: sender, EgressFloor: envelope.EgressPublicOK}
	for _, node := range []*backupHomeMeshNode{source, target} {
		if stored, err := node.store.DeliverHomeMessageCopy(copy); err != nil || !stored {
			t.Fatalf("store copy on %s: stored=%t err=%v", truncate(node.identity), stored, err)
		}
	}
	_, entries, err := source.store.AcknowledgeEntries(record.Member, []string{copy.MessageID}, source.identity)
	if err != nil || len(entries) != 1 {
		t.Fatalf("acknowledge source: entries=%v err=%v", entries, err)
	}
	source.manager.BroadcastHomeAck(record.Member, entries)
	routes := 0
	if err := source.store.ForEachProtectedAcknowledgementRoute(func(owner string, route messaging.AcknowledgementRoute) error {
		routes++
		if owner != record.Member || !containsHome(route.Homes, target.identity) {
			t.Fatalf("protected route owner=%s homes=%v", owner, route.Homes)
		}
		return nil
	}); err != nil || routes != 1 {
		t.Fatalf("protected acknowledgement routes=%d err=%v", routes, err)
	}
	source.manager.Stop()

	sourceNow = base.Add(3 * time.Second)
	if _, live, err := source.registry.Current(record.Member); err != nil || live {
		t.Fatalf("expired source claim live=%t err=%v", live, err)
	}
	source.restartManager(t)
	source.manager.pex.mu.Lock()
	source.manager.pex.candidates[target.identity] = &peerCandidate{
		Identity: target.identity, URL: "wss://node.invalid/mesh", Floor: envelope.EgressPublicOK, AdvertisedAt: time.Now(),
	}
	source.manager.pex.mu.Unlock()
	source.manager.refreshBackupHomePeers()
	if _, selected := source.manager.backupHomePeerSnapshot()[target.identity]; !selected {
		t.Fatal("restart did not rebuild co-home debt from protected acknowledgement")
	}

	server := httptest.NewServer(target.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, source, server)
	deadline := time.Now().Add(5 * time.Second)
	for target.store.Count() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := target.store.Count(); got != 0 {
		t.Fatalf("target messages after acknowledgement catch-up = %d, want 0", got)
	}
}

func newRestartDebtNode(t *testing.T, privateKey *ec.PrivateKey, now func() time.Time) *backupHomeMeshNode {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(privateKey.PubKey().Compressed())
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 10, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: identity, Now: now,
	})
	node := &backupHomeMeshNode{key: privateKey, identity: identity, store: store, registry: registry}
	node.restartManager(t)
	t.Cleanup(func() { _ = store.Close() })
	return node
}

func signedExpiringHomeRecord(t *testing.T, member *ec.PrivateKey, homes []string, issued, expires time.Time) messaging.PrivateHomeRecord {
	t.Helper()
	record := messaging.PrivateHomeRecord{
		Kind: messaging.PrivateHomeClaim, Member: hex.EncodeToString(member.PubKey().Compressed()),
		Homes: homes, IssuedAt: issued.UnixMilli(), ExpiresAt: expires.Unix(), EgressFloor: envelope.EgressPublicOK,
	}
	w, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: member})
	if err != nil {
		t.Fatal(err)
	}
	result, err := w.CreateSignature(context.Background(), wallet.CreateSignatureArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: 1, Protocol: "anvil private home"}, KeyID: "1",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
		},
		Data: messaging.PrivateHomeCanonicalBytes(record),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	record.Signature = hex.EncodeToString(result.Signature.Serialize())
	return record
}

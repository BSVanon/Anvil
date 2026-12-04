package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1LegacyPeerWithoutFloorStillRelaysOnOpenPath(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	a := newBackupHomeMeshNode(t, keys[0], 0)
	b := newBackupHomeMeshNode(t, keys[1], 0)
	c := newBackupHomeMeshNode(t, keys[2], 0)
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a, serverB)
	connectBackupNode(t, c, serverB)
	waitForBackupPeerState(t, b.manager, a.identity, true)
	waitForBackupPeerState(t, b.manager, c.identity, true)

	homes := []string{a.identity, b.identity, c.identity}
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, backupHomeKeys(t, 1)[0], homes, time.Now().UnixMilli())
	raw, err := json.Marshal(HomeClaimPayload{Records: []messaging.PrivateHomeRecord{record}})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.manager.onHomeClaim(a.identity, raw); err != nil {
		t.Fatal(err)
	}
	waitForPrivateHomeClaim(t, b.registry, record.Member)
	waitForPrivateHomeClaim(t, c.registry, record.Member)
	stored, ok, err := b.registry.Current(record.Member)
	if err != nil || !ok || stored.EgressFloor != envelope.EgressPublicOK {
		t.Fatalf("legacy record at relay = %+v, present=%v err=%v", stored, ok, err)
	}
}

func TestBH1AllHomeFamiliesKeepFloorDuringRelayReconnect(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	identities := make([]string, len(keys))
	for i, key := range keys {
		identities[i] = hex.EncodeToString(key.PubKey().Compressed())
	}
	b := newBackupHomeMeshNode(t, keys[1], 0)
	c := newBackupHomeMeshNode(t, keys[2], 0)
	storeA, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	registryA := messaging.NewPrivateHomeStore(storeA, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: identities, OwnIdentity: identities[0],
	})
	a := &backupHomeMeshNode{key: keys[0], identity: identities[0], store: storeA, registry: registryA}
	a.manager = NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{b.identity},
	})
	a.manager.SetMsgStore(storeA)
	a.manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registryA})
	t.Cleanup(func() {
		a.manager.Stop()
		_ = storeA.Close()
	})
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a, serverB)
	connectBackupNode(t, c, serverB)
	waitForBackupPeerState(t, b.manager, a.identity, true)
	waitForBackupPeerState(t, b.manager, c.identity, true)

	homes := append([]string(nil), identities...)
	sort.Strings(homes)
	owners := backupHomeKeys(t, 3)
	now := time.Now().UnixMilli()
	claim := signedGossipHomeRecord(t, owners[0], homes, now)
	releasedClaim := signedGossipHomeRecord(t, owners[1], homes, now+1)
	revokedClaim := signedGossipHomeRecord(t, owners[2], homes, now+3)
	for _, record := range []messaging.PrivateHomeRecord{claim, releasedClaim, revokedClaim} {
		if err := a.registry.Apply(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	var leaked atomic.Int64
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		if identity == c.identity && protectedHomeFrame(payload) {
			leaked.Add(1)
		}
	}
	a.manager.ResyncPrivateHomes()
	for _, record := range []messaging.PrivateHomeRecord{claim, releasedClaim, revokedClaim} {
		waitForPrivateHomeClaim(t, b.registry, record.Member)
	}

	release := signedBH1HomeRelease(t, owners[1], now+4)
	if err := a.registry.Apply(context.Background(), release); err != nil {
		t.Fatal(err)
	}
	if _, err := a.registry.ApplyRevocationWithFloor(
		revokedClaim.Member, revokedClaim.IssuedAt, envelope.EgressMembersOnly,
	); err != nil {
		t.Fatal(err)
	}

	acked := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "floor-ack", Sender: b.identity, Recipient: claim.Member,
		MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: b.identity, EgressFloor: envelope.EgressMembersOnly}
	if _, err := a.store.DeliverHomeMessageCopy(acked); err != nil {
		t.Fatal(err)
	}
	_, entries, err := a.store.AcknowledgeEntries(claim.Member, []string{acked.MessageID}, a.identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.ProtectAcknowledgementEntries(
		claim.Member, entries, homes, envelope.EgressMembersOnly, a.identity,
	); err != nil {
		t.Fatal(err)
	}
	copy := acked
	copy.MessageID = "floor-copy"
	if _, err := a.store.DeliverHomeMessageCopy(copy); err != nil {
		t.Fatal(err)
	}

	a.manager.ResyncPrivateHomes()
	b.manager.ResyncPrivateHomes()
	if got := leaked.Load(); got != 0 {
		t.Fatalf("public target received %d protected relayed home-family frames", got)
	}
	if messages, err := c.store.List(claim.Member, "inbox"); err != nil || len(messages) != 0 {
		t.Fatalf("public target stored protected copy: messages=%d err=%v", len(messages), err)
	}
	for _, record := range []messaging.PrivateHomeRecord{claim, releasedClaim, revokedClaim} {
		if _, ok, err := c.registry.Current(record.Member); err != nil || ok {
			t.Fatalf("public target stored protected record %s: present=%t err=%v", truncate(record.Member), ok, err)
		}
	}
}

func protectedHomeFrame(payload []byte) bool {
	message, err := Decode(payload)
	if err != nil {
		return false
	}
	switch message.Type {
	case MsgHomeClaim:
		var body HomeClaimPayload
		_ = json.Unmarshal(message.Data, &body)
		for _, record := range body.Records {
			if record.EgressFloor == envelope.EgressMembersOnly {
				return true
			}
		}
	case MsgHomeRevoke:
		var body HomeRevokePayload
		_ = json.Unmarshal(message.Data, &body)
		return body.EgressFloor == envelope.EgressMembersOnly
	case MsgHomeAck:
		var body HomeAckPayload
		_ = json.Unmarshal(message.Data, &body)
		return body.EgressFloor == envelope.EgressMembersOnly
	case MsgHomeStatus:
		var body HomeStatusPayload
		_ = json.Unmarshal(message.Data, &body)
		for _, applied := range body.Applied {
			if applied.EgressFloor == envelope.EgressMembersOnly {
				return true
			}
		}
	case MsgHomeCopy:
		var body HomeCopyPayload
		_ = json.Unmarshal(message.Data, &body)
		for _, item := range body.Items {
			var copy messaging.HomeMessageCopy
			_ = json.Unmarshal(item.Data, &copy)
			if copy.EgressFloor == envelope.EgressMembersOnly {
				return true
			}
		}
	}
	return false
}

func TestBH1ClosedHomeRecordFloorSurvivesOpenRelay(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	identities := make([]string, len(keys))
	for i, key := range keys {
		identities[i] = hex.EncodeToString(key.PubKey().Compressed())
	}

	b := newBackupHomeMeshNode(t, keys[1], 0)
	c := newBackupHomeMeshNode(t, keys[2], 0)
	storeA, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })
	registryA := messaging.NewPrivateHomeStore(storeA, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: identities, OwnIdentity: identities[0],
	})
	a := &backupHomeMeshNode{key: keys[0], identity: identities[0], store: storeA, registry: registryA}
	a.manager = NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{identities[1]},
	})
	a.manager.SetMsgStore(storeA)
	a.manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registryA})
	t.Cleanup(a.manager.Stop)

	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a, serverB)
	connectBackupNode(t, c, serverB)

	owner := backupHomeKeys(t, 1)[0]
	homes := append([]string(nil), identities...)
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, owner, homes, time.Now().UnixMilli())
	if err := registryA.ApplyLocal(context.Background(), record, nil, nil); err != nil {
		t.Fatal(err)
	}
	a.manager.BroadcastHomeRecord(record)
	waitForPrivateHomeClaim(t, b.registry, record.Member)
	time.Sleep(200 * time.Millisecond)
	if _, ok, err := c.registry.Current(record.Member); err != nil || ok {
		t.Fatalf("public home received closed-origin record through open relay: present=%v err=%v", ok, err)
	}
}

func TestBH1AcknowledgementTargetsSurviveClaimChangesOnReconnect(t *testing.T) {
	for _, change := range []string{"release", "rotation", "revocation"} {
		t.Run(change, func(t *testing.T) {
			keys := backupHomeKeys(t, 3)
			a := newBackupHomeMeshNode(t, keys[0], 0)
			b := newBackupHomeMeshNode(t, keys[1], 0)
			serverB := httptest.NewServer(b.manager.MeshHandler())
			t.Cleanup(serverB.Close)
			connectBackupNode(t, a, serverB)

			owner := keys[2]
			record := applyBackupClaim(t, b, owner, []string{a.identity, b.identity})
			waitForPrivateHomeClaim(t, a.registry, record.Member)
			copy := messaging.HomeMessageCopy{Message: messaging.Message{
				MessageID: "protected-ack-" + change, Sender: b.identity, Recipient: record.Member,
				MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
			}, AttestedBy: "local", EgressFloor: envelope.EgressPublicOK}
			copyAtA := copy
			copyAtA.AttestedBy = b.identity
			if _, err := a.store.DeliverHomeMessageCopy(copyAtA); err != nil {
				t.Fatal(err)
			}
			if _, err := b.store.DeliverHomeMessageCopy(copy); err != nil {
				t.Fatal(err)
			}
			a.manager.Stop()
			waitForBackupPeerState(t, b.manager, a.identity, false)

			_, entries, err := b.store.AcknowledgeEntries(record.Member, []string{copy.MessageID}, b.identity)
			if err != nil {
				t.Fatal(err)
			}
			b.manager.BroadcastHomeAck(record.Member, entries)

			switch change {
			case "release":
				release := signedBH1HomeRelease(t, owner, record.IssuedAt+1)
				if err := b.registry.Apply(context.Background(), release); err != nil {
					t.Fatal(err)
				}
				b.manager.BroadcastHomeRecord(release)
			case "rotation":
				rotated := signedGossipHomeRecord(t, owner, []string{b.identity}, record.IssuedAt+1)
				if err := b.registry.Apply(context.Background(), rotated); err != nil {
					t.Fatal(err)
				}
				b.manager.BroadcastHomeRecord(rotated)
			case "revocation":
				before, changed, err := b.registry.RevokeMember(record.Member)
				if err != nil || !changed {
					t.Fatalf("revoke = %v, %v", changed, err)
				}
				b.manager.BroadcastHomeRevoke(record.Member, before)
			}
			replayEntries := 0
			if err := b.store.ForEachProtectedAcknowledgementPage(a.identity, maxHomeAckIDs, b.identity,
				func(recipient string, entries []string, _ messaging.AcknowledgementRoute) error {
					if recipient == record.Member {
						replayEntries += len(entries)
					}
					return nil
				}); err != nil || replayEntries == 0 {
				t.Fatalf("protected acknowledgement route missing after %s: entries=%d err=%v", change, replayEntries, err)
			}
			var ackFrames atomic.Int32
			b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
				frame, err := Decode(payload)
				if err == nil && identity == a.identity && frame.Type == MsgHomeAck {
					ackFrames.Add(1)
				}
			}

			a.restartManager(t)
			connectBackupNode(t, a, serverB)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if held, err := a.store.List(record.Member, "inbox"); err == nil && len(held) == 0 {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			held, err := a.store.List(record.Member, "inbox")
			t.Fatalf("acknowledgement was not replayed after %s: held=%d frames=%d err=%v", change, len(held), ackFrames.Load(), err)
		})
	}
}

func signedBH1HomeRelease(t *testing.T, member *ec.PrivateKey, issuedAt int64) messaging.PrivateHomeRecord {
	t.Helper()
	record := messaging.PrivateHomeRecord{
		Kind: messaging.PrivateHomeRelease, Member: hex.EncodeToString(member.PubKey().Compressed()),
		Homes: []string{}, IssuedAt: issuedAt,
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

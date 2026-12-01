package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

type classSendDirectory struct {
	entry SHIPPeerInfo
}

func (d *classSendDirectory) ForEachSHIP(fn func(string, string, string, string, string) bool) {
	fn(d.entry.IdentityPub, d.entry.Domain, d.entry.NodeName, d.entry.Version, d.entry.Topic)
}
func (*classSendDirectory) AddSHIPPeerFromGossip(string, string, string, string, string) error {
	return nil
}
func (*classSendDirectory) RemoveSHIPPeerByIdentity(string) {}

type classSendFixture struct {
	manager   *Manager
	classID   string
	classKey  *ec.PrivateKey
	localKey  *ec.PrivateKey
	localPeer *auth.Peer
	received  chan []byte
	directory *classSendDirectory
}

func newClassSendFixture(t *testing.T, configured ...PeerClass) *classSendFixture {
	t.Helper()
	class := PeerClass{Name: "feed", ReceiveTopics: []string{"allowed:"}, RatePerSec: 5, RateBurst: 50}
	if len(configured) > 0 {
		class = configured[0]
	}
	localKey, _ := ec.NewPrivateKey()
	classKey, _ := ec.NewPrivateKey()
	localID := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	classID := fmt.Sprintf("%x", classKey.PubKey().Compressed())
	class.Peers = []string{classID}
	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	classPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, classKey), Transport: right})
	received := make(chan []byte, 16)
	classPeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	if err := localPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := classPeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = localPeer.Stop()
		_ = classPeer.Stop()
	})
	directory := &classSendDirectory{entry: SHIPPeerInfo{
		IdentityPub: localID, Domain: "https://node.invalid", NodeName: "node", Version: "test", Topic: "topic",
	}}
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), Store: store, IdentityKey: localKey,
		OverlayDir: directory, LocalPubkeys: []string{localID}, LocalInterests: []string{""},
		Classes: []PeerClass{class},
	})
	manager.peers[classID] = &MeshPeer{Peer: localPeer, IdentityPK: classKey.PubKey(), admitted: true}
	manager.interests[classID] = []string{""}
	if err := manager.sendControl(localPeer, classKey.PubKey(), interestControl{Prefixes: []string{"allowed:"}}); err != nil {
		t.Fatalf("establish recorded class connection: %v", err)
	}
	select {
	case <-received:
	default:
		t.Fatal("recorded class connection did not receive its control frame")
	}
	return &classSendFixture{manager, classID, classKey, localKey, localPeer, received, directory}
}

func (f *classSendFixture) signedEnvelope(t *testing.T, topic string) *envelope.Envelope {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(f.localKey)
	return env
}

func TestClassSendPolicyCoversEveryApplicationPath(t *testing.T) {
	classShapes := []struct {
		name  string
		class PeerClass
	}{
		{"no send keys", PeerClass{Name: "feed", ReceiveTopics: []string{"allowed:"}, RatePerSec: 5, RateBurst: 50}},
		{"all send topics public", PeerClass{Name: "feed", ReceiveTopics: []string{"allowed:"}, SendTopics: []string{""}, Exposure: "public", RatePerSec: 5, RateBurst: 50}},
	}
	tests := []struct {
		name string
		path sendPath
		call func(*testing.T, *classSendFixture)
	}{
		{"envelope forward", sendEnvelope, func(t *testing.T, f *classSendFixture) { f.manager.BroadcastEnvelope(f.signedEnvelope(t, "topic")) }},
		{"heartbeat", sendHeartbeat, func(t *testing.T, f *classSendFixture) {
			f.manager.BroadcastHeartbeat(f.signedEnvelope(t, "mesh:heartbeat"))
		}},
		{"catch-up serve", sendCatchUpResponse, func(t *testing.T, f *classSendFixture) {
			raw, _ := json.Marshal(DataRequestPayload{Topic: "topic", Limit: 10})
			if err := f.manager.onDataRequest(f.classID, f.classKey.PubKey(), raw); err != nil {
				t.Fatal(err)
			}
		}},
		{"SHIP announce", sendSHIP, func(_ *testing.T, f *classSendFixture) { f.manager.announceSHIP(f.localPeer, f.classID) }},
		{"SHIP reannounce", sendSHIP, func(_ *testing.T, f *classSendFixture) { f.manager.ReannounceToAll() }},
		{"SHIP forward", sendSHIP, func(_ *testing.T, f *classSendFixture) {
			f.manager.forwardSHIPToAll("", SHIPSyncPayload{Peers: []SHIPPeerInfo{f.directory.entry}})
		}},
		{"slash", sendSlash, func(_ *testing.T, f *classSendFixture) {
			f.manager.broadcastSlashWarning(f.classID, SlashDoublePublish, "evidence")
		}},
		{"message", sendMessage, func(_ *testing.T, f *classSendFixture) {
			f.manager.ForwardMessage(&messaging.Message{MessageID: "m", Sender: "s", Recipient: "r", MessageBox: "inbox", Body: "body"})
		}},
		{"home record", sendHomeRecord, func(_ *testing.T, f *classSendFixture) {
			f.manager.allowlist.set = map[string]struct{}{f.classID: {}}
			f.manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: messaging.NewPrivateHomeStore(nil, messaging.PrivateHomeOptions{MaxMembers: 1, MaxTTL: 3600, AllowedHomes: []string{f.classID}})})
			f.manager.BroadcastHomeRecord(messaging.PrivateHomeRecord{Kind: "claim", Member: "member", Homes: []string{f.classID}, IssuedAt: 1, ExpiresAt: 2, Signature: "signature"})
		}},
		{"ACME", sendACME, func(_ *testing.T, f *classSendFixture) {
			f.manager.BroadcastACMEChallenge("token", []byte("value"), time.Now().Add(time.Minute))
		}},
		{"transaction", sendTransaction, func(_ *testing.T, f *classSendFixture) { f.manager.AnnounceTx("txid", 1, "") }},
	}
	for _, shape := range classShapes {
		t.Run(shape.name, func(t *testing.T) {
			covered := make(map[sendPath]bool)
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					fixture := newClassSendFixture(t, shape.class)
					test.call(t, fixture)
					wantFrame := shape.name == "all send topics public" &&
						(test.path == sendEnvelope || test.path == sendHeartbeat || test.path == sendCatchUpResponse)
					select {
					case payload := <-fixture.received:
						if !wantFrame {
							t.Fatalf("class connection received application payload on %s: %x", test.path, payload)
						}
					default:
						if wantFrame {
							t.Fatalf("class connection did not receive envelope payload on %s", test.path)
						}
					}
					covered[test.path] = true
				})
			}
			for _, path := range allApplicationSendPaths {
				if !covered[path] {
					t.Errorf("real-caller table does not cover %s", path)
				}
			}
		})
	}
}

func TestClassEnvelopeWriterEnforcesStoredFloor(t *testing.T) {
	for _, test := range []struct {
		name     string
		exposure string
		want     bool
	}{
		{"private class receives protected envelope", "private", true},
		{"public class does not receive protected envelope", "public", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newClassSendFixture(t, PeerClass{
				Name: "feed", ReceiveTopics: []string{"topic:"}, SendTopics: []string{"topic:"},
				Exposure: test.exposure, RatePerSec: 5, RateBurst: 50,
			})
			env := fixture.signedEnvelope(t, "topic:item")
			if err := fixture.manager.store.IngestFrom(env, envelope.MemberOrigin()); err != nil {
				t.Fatal(err)
			}
			fixture.manager.BroadcastEnvelope(env)
			select {
			case <-fixture.received:
				if !test.want {
					t.Fatal("central writer sent protected envelope to public class")
				}
			default:
				if test.want {
					t.Fatal("central writer withheld protected envelope from private class")
				}
			}
		})
	}
}

func TestClassEnvelopeWriterUsesFirstStoredDuplicateOrigin(t *testing.T) {
	fixture := newClassSendFixture(t, PeerClass{
		Name: "feed", ReceiveTopics: []string{"topic:"}, SendTopics: []string{"topic:"},
		Exposure: "public", RatePerSec: 5, RateBurst: 50,
	})
	env := fixture.signedEnvelope(t, "topic:item")
	if err := fixture.manager.store.IngestFrom(env, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	raw, _ := env.Marshal()
	duplicate, _ := envelope.UnmarshalEnvelope(raw)
	if err := fixture.manager.store.IngestFrom(duplicate, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	fixture.manager.BroadcastEnvelope(duplicate)
	select {
	case <-fixture.received:
	default:
		t.Fatal("later protected duplicate retracted public first-seen origin")
	}
}

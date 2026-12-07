package gossip

import (
	"encoding/hex"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// mfClosedNode builds closed member A. B (its home) and the public peers C
// and D are allowed through the closed gate, but C and D sit in a public
// class. A publishes its own SHIP advert (PT on: LocalPubkeys names A) next to
// one advert it learned from the closed network.
func mfClosedNode(t *testing.T, keys []*ec.PrivateKey, memberAdvertKey *ec.PrivateKey) (*bh2HomeNode, *envelope.Store) {
	t.Helper()
	ids := make([]string, len(keys))
	for i, key := range keys {
		ids[i] = hex.EncodeToString(key.PubKey().Compressed())
	}
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: ids, OwnIdentity: ids[0],
	})
	envelopes, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	memberAdvert := hex.EncodeToString(memberAdvertKey.PubKey().Compressed())
	if err := directory.AddSHIPPeerFromGossipOrigin(ids[0], "own.example", "own", "1", "tm_published", envelope.LocalOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSHIPPeerFromGossipOrigin(memberAdvert, "closed.example", "closed", "1", "tm_closed", envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], Store: envelopes, OverlayDir: directory,
		LocalPubkeys: []string{ids[0]}, AllowedPeers: ids[1:],
		Classes: []PeerClass{{Name: "public", Peers: ids[2:], Exposure: "public", SendTopics: []string{"pub:"}}},
	})
	manager.SetMsgStore(store)
	copyTTL := int64(1)
	manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: registry, TargetedHomes: true, ForwardCopyTTLSeconds: &copyTTL,
		Home: messaging.NewPrivateHomeResolver(registry, ids[0], messaging.AlwaysUnadvertised),
	})
	boxes, err := capbox.Open(filepath.Join(t.TempDir(), "capbox"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	boxes.SetFeeds(capbox.FeedOptions{})
	boxes.SetSink(bh2MessageSink{store: store, origin: ids[0]})
	manager.SetCapboxStore(boxes)
	t.Cleanup(func() {
		manager.Stop()
		_ = boxes.Close()
		_ = directory.Close()
		_ = envelopes.Close()
		_ = store.Close()
	})
	base := &backupHomeMeshNode{key: keys[0], identity: ids[0], store: store, registry: registry, manager: manager}
	return &bh2HomeNode{backupHomeMeshNode: base, boxes: boxes}, envelopes
}

func mfSignedEnvelope(t *testing.T, key *ec.PrivateKey, topic, payload string) *envelope.Envelope {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(key)
	return env
}

// MF-R2b part 1, four nodes: closed member A, its home B, public peers C and
// D, PT on. Whatever enters A through the closed network (B's copies, a
// member-origin envelope, a protected message, a member advert) and whatever
// A holds for the owner stays inside: C and D are sent only what A published
// as public, and store nothing of the owner's. C is even named as one of the
// owner's homes; being a public class, it is still refused.
//
// Guards covered: allowEnvelopeEgress (the floor check; class_policy.go) for
// envelopes, and allowNonEnvelopeEgress with allowPeerSend for every other
// path. Mutations are recorded in the claim list.
func TestClosedMemberNeverReachesPublicPeersWithPublishedTopicsOn(t *testing.T) {
	keys := backupHomeKeys(t, 6)
	a, envelopes := mfClosedNode(t, keys[:4], keys[5])
	b := newBH2HomeNode(t, 1, keys)
	c := newBH2HomeNode(t, 2, keys)
	d := newBH2HomeNode(t, 3, keys)
	owner := keys[4]
	record := signedExpiringHomeRecord(t, owner, sortedHomes(a.identity, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	for _, node := range []*bh2HomeNode{a, b, c} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	frames := recordFrames(a.manager)
	var envMu sync.Mutex
	received := map[string][]string{}
	for name, node := range map[string]*bh2HomeNode{"b": b, "c": c, "d": d} {
		name := name
		node.manager.SetOnEnvelopeHook(func(env *envelope.Envelope) {
			envMu.Lock()
			received[name] = append(received[name], env.Topic)
			envMu.Unlock()
		})
	}

	server := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(server.Close)
	for _, node := range []*bh2HomeNode{b, c, d} {
		connectBackupNode(t, node.backupHomeMeshNode, server)
		waitForBackupPeerState(t, a.manager, node.identity, true)
		// Every peer asks A for every topic, so only A's egress rules decide
		// what each is sent.
		target, ok := node.manager.targetForIdentity(a.identity)
		if !ok {
			t.Fatal("peer is not connected to A")
		}
		if err := node.manager.sendControl(target.peer, target.identityPK, interestControl{Prefixes: []string{""}}); err != nil {
			t.Fatal(err)
		}
	}
	waitForHomeVersion(t, a.manager, b.identity, privateHomeCopyAckVersion)
	a.manager.BroadcastHomeRecord(record)

	// A's own published advert and the closed-network advert reach B (the
	// control) at connect time.
	waitForMesh(t, 5*time.Second, func() bool { return frames.kinds(b.identity, MsgSHIPSync) > 0 })

	waitForMesh(t, 5*time.Second, func() bool {
		a.manager.mu.RLock()
		defer a.manager.mu.RUnlock()
		return len(a.manager.interests[b.identity]) > 0 && len(a.manager.interests[c.identity]) > 0 &&
			len(a.manager.interests[d.identity]) > 0
	})
	// Envelopes: one entered through the closed network, one A holds as public.
	closedEnv := mfSignedEnvelope(t, keys[5], "pub:closed", `{"v":"closed-network-envelope"}`)
	openEnv := mfSignedEnvelope(t, keys[5], "pub:open", `{"v":"public-envelope"}`)
	if err := envelopes.IngestFrom(closedEnv, envelope.MemberOrigin()); err != nil {
		t.Fatal(err)
	}
	if err := envelopes.IngestFrom(openEnv, envelope.LocalOrigin()); err != nil {
		t.Fatal(err)
	}
	a.manager.BroadcastEnvelope(closedEnv)
	a.manager.BroadcastEnvelope(openEnv)

	// A protected message that entered through the closed network.
	protected := messaging.Message{
		MessageID: "mf-closed-message", Sender: hex.EncodeToString(keys[5].PubKey().Compressed()),
		Recipient: record.Member, MessageBox: "inbox", Body: "mf-closed-message-body", Timestamp: time.Now().Unix(),
	}
	if _, err := a.store.Deliver(&protected, b.identity, envelope.EgressMembersOnly); err != nil {
		t.Fatal(err)
	}
	a.manager.relayMessageForward("", MsgForwardPayload{Message: protected, OriginNode: b.identity}, envelope.EgressMembersOnly)

	// Queue, feed and a copy that originates at B and enters A as a member.
	queue, queueSecret, err := a.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.boxes.Send(capbox.SendRequest{ID: queue.ID, Secret: queueSecret, Body: []byte("mf-queue-body")}); err != nil {
		t.Fatal(err)
	}
	feed, err := a.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.boxes.PostToFeed(record.Member, feed.ID, []byte("mf-feed-body")); err != nil {
		t.Fatal(err)
	}
	fromB, fromBSecret, err := b.boxes.Create(record.Member, capbox.QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.boxes.Send(capbox.SendRequest{ID: fromB.ID, Secret: fromBSecret, Body: []byte("mf-from-home-body")}); err != nil {
		t.Fatal(err)
	}

	// The closed side did receive everything (controls: the paths ran).
	closedSideReceived := waitBH2(t, func() bool {
		queues, _ := b.boxes.List(record.Member)
		feeds, _ := b.boxes.ListFeeds(record.Member)
		fromBAtA, _ := a.boxes.List(record.Member)
		envMu.Lock()
		defer envMu.Unlock()
		return len(queues) >= 1 && len(feeds) == 1 && len(fromBAtA) == 2 && containsTopic(received["b"], "pub:closed")
	})
	publicReceived := waitBH2(t, func() bool {
		envMu.Lock()
		defer envMu.Unlock()
		return containsTopic(received["c"], "pub:open") && containsTopic(received["d"], "pub:open")
	})
	time.Sleep(300 * time.Millisecond) // let a late leak, if any, arrive

	// Public peers received the public envelope and nothing that entered
	// through the closed network.
	envMu.Lock()
	for _, name := range []string{"c", "d"} {
		for _, topic := range received[name] {
			if topic != "pub:open" {
				t.Fatalf("public peer %s received envelope topic %q", name, topic)
			}
		}
	}
	envMu.Unlock()
	for _, node := range []*bh2HomeNode{c, d} {
		for _, frame := range frames.to(node.identity) {
			switch frame.kind {
			case MsgData:
				if !strings.Contains(frame.raw, "public-envelope") || strings.Contains(frame.raw, "closed-network-envelope") {
					t.Fatalf("data frame to public peer %s: %.200s", truncate(node.identity), frame.raw)
				}
			default:
				t.Fatalf("public peer %s was sent a %s frame (%s): %.200s", truncate(node.identity), frame.kind, frame.path, frame.raw)
			}
		}
		for _, needle := range []string{record.Member, queue.ID, feed.ID, fromB.ID, "tm_closed", "tm_published",
			"mf-closed-message", "own.example", "closed.example"} {
			if got := frames.containing(node.identity, needle); len(got) != 0 {
				t.Fatalf("public peer %s was sent %q: %.200s", truncate(node.identity), needle, got[0].raw)
			}
		}
		if queues, _ := node.boxes.List(record.Member); len(queues) != 0 {
			t.Fatalf("public peer stored %d queues", len(queues))
		}
		if feeds, _ := node.boxes.ListFeeds(record.Member); len(feeds) != 0 {
			t.Fatalf("public peer stored %d feeds", len(feeds))
		}
		if node.store.Count() != 0 {
			t.Fatalf("public peer stored %d messages", node.store.Count())
		}
		if _, found, _ := node.registry.Current(record.Member); found && node == d {
			t.Fatal("unnamed public peer stored the owner's home claim")
		}
	}
	// C is a named but public home: it must not have been given the claim
	// either (the claim is itself protected, its floor is members only).
	if got := frames.kinds(c.identity, MsgHomeClaim) + frames.kinds(c.identity, MsgHomeCopy); got != 0 {
		t.Fatalf("named public home was sent %d home frames", got)
	}
	// The controls: the paths ran, so the absences above are not vacuous.
	if !closedSideReceived {
		t.Fatal("the closed side did not receive the queue, feed, copies and envelope")
	}
	if !publicReceived {
		t.Fatal("the public peers did not receive the public envelope")
	}
	if frames.kinds(b.identity, MsgHomeCopy) == 0 {
		t.Fatal("the closed home was sent no home copy")
	}
	if len(frames.containing(b.identity, "own.example")) == 0 || len(frames.containing(b.identity, "closed.example")) == 0 {
		t.Fatal("the closed home was not sent both the published advert and the closed-network advert")
	}
}

func containsTopic(topics []string, want string) bool {
	for _, topic := range topics {
		if topic == want {
			return true
		}
	}
	return false
}

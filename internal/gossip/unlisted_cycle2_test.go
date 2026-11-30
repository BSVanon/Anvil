package gossip

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestDefaultUnlistedClosureLeavesPublicBytesUnchanged(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	env := &envelope.Envelope{
		Type: "data", Topic: "baseline", Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix(),
	}
	env.Sign(key)
	if err := store.Ingest(env); err != nil {
		t.Fatal(err)
	}
	beforeEnvelopes, _ := store.QueryPublicExactTopic("baseline", 10, 0)
	beforeSummary, _ := json.Marshal(store.PublicTopics())
	before, _ := json.Marshal(beforeEnvelopes)

	_ = NewManager(ManagerConfig{Store: store})
	afterEnvelopes, _ := store.QueryPublicExactTopic("baseline", 10, 0)
	afterSummary, _ := json.Marshal(store.PublicTopics())
	after, _ := json.Marshal(afterEnvelopes)
	if !bytes.Equal(before, after) || !bytes.Equal(beforeSummary, afterSummary) {
		t.Fatalf("default public bytes changed: envelopes %s -> %s, topics %s -> %s", before, after, beforeSummary, afterSummary)
	}
}

func TestLearningUnlistedRetroactivelyPurgesPresence(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{Store: store, PeerExchange: true, MaxExchangePeers: 2})

	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat",
		Payload: `{"mesh_url":"wss://peer.example/mesh"}`,
		TTL:     300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(key)
	heartbeat.Pubkey = strings.ToUpper(fmt.Sprintf("%x", key.PubKey().Uncompressed()))
	raw, _ := heartbeat.Marshal()
	if err := manager.onData("relay", raw); err != nil {
		t.Fatal(err)
	}
	data := &envelope.Envelope{
		Type: "data", Topic: "sweep:data", Payload: `{}`,
		TTL: 300, Timestamp: heartbeat.Timestamp + 1,
	}
	data.Sign(key)
	data.Pubkey = strings.ToUpper(fmt.Sprintf("%x", key.PubKey().Uncompressed()))
	if err := store.Ingest(data); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 1 {
		t.Fatalf("heartbeat setup count = %d, want 1", len(got))
	}
	if status := manager.PeerExchangeStatus(); status.Candidates != 1 {
		t.Fatalf("peer-exchange setup = %+v, want one candidate", status)
	}

	manager.setPeerUnlisted(identity, true)

	if got, _ := store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 0 {
		t.Fatalf("retained %d heartbeat(s) after unlisted transition", len(got))
	}
	if status := manager.PeerExchangeStatus(); status.Candidates != 0 {
		t.Fatalf("peer-exchange candidate survived unlisted transition: %+v", status)
	}
	if got, _ := store.QueryPublicExactTopic("sweep:data", 10, 0); len(got) != 1 {
		t.Fatalf("public read returned %d relayed envelope(s), want 1", len(got))
	}
	if got, _ := store.QueryPublicTopicPrefix("sweep:data", 10, envelope.PageCursor{}); len(got) != 1 {
		t.Fatalf("mesh catch-up read returned %d relayed envelope(s), want 1", len(got))
	}
	if got, _ := store.QueryExactTopicAll("sweep:data", 0); len(got) != 1 {
		t.Fatalf("operator read count = %d, want retained data envelope", len(got))
	}
}

func TestUnlistedSignedDataEnvelopeIsStillStored(t *testing.T) {
	unlistedKey, _ := ec.NewPrivateKey()
	unlistedID := fmt.Sprintf("%x", unlistedKey.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{Store: store})
	manager.setPeerUnlisted(unlistedID, true)

	env := &envelope.Envelope{
		Type: "data", Topic: "relayed:data", Payload: `{}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	env.Sign(unlistedKey)
	raw, _ := env.Marshal()
	if disposition, err := manager.onDataAfterClassRate("relay", raw, false); err != nil || disposition != dataAccepted {
		t.Fatalf("unlisted-signed relayed data disposition=%v err=%v", disposition, err)
	}
	if got, _ := store.QueryPublicExactTopic("relayed:data", 10, 0); len(got) != 1 {
		t.Fatalf("public relayed-data count = %d, want 1", len(got))
	}
}

func TestSHIPFilteringUsesNamedCanonicalIdentityNotSender(t *testing.T) {
	senderKey, _ := ec.NewPrivateKey()
	listedKey, _ := ec.NewPrivateKey()
	sender := fmt.Sprintf("%x", senderKey.PubKey().Compressed())
	listed := fmt.Sprintf("%x", listedKey.PubKey().Compressed())
	entry := SHIPPeerInfo{
		IdentityPub: strings.ToUpper(fmt.Sprintf("%x", listedKey.PubKey().Uncompressed())),
		Domain:      "https://listed.invalid", Topic: "topic",
	}
	canonicalDirectory := &unlistedSHIPDirectory{}
	canonicalManager := NewManager(ManagerConfig{OverlayDir: canonicalDirectory})
	_, forward := canonicalManager.storeAndSelectSHIP([]SHIPPeerInfo{entry})
	if len(canonicalDirectory.stored) != 1 || canonicalDirectory.stored[0].IdentityPub != listed {
		t.Fatalf("stored entries are not canonical: %+v", canonicalDirectory.stored)
	}
	if len(forward) != 1 || forward[0].IdentityPub != listed {
		t.Fatalf("forwarded entries are not canonical: %+v", forward)
	}

	directory := &unlistedSHIPDirectory{}
	manager := NewManager(ManagerConfig{OverlayDir: directory})
	manager.setPeerUnlisted(sender, true)
	raw, _ := json.Marshal(SHIPSyncPayload{Peers: []SHIPPeerInfo{entry}})
	if err := manager.onSHIPSync(sender, raw); err != nil {
		t.Fatal(err)
	}
	if len(directory.stored) != 1 {
		t.Fatalf("stored entries = %d, want listed record from unlisted sender", len(directory.stored))
	}
	if directory.stored[0].IdentityPub != listed {
		t.Fatalf("stored identity = %q, want canonical %q", directory.stored[0].IdentityPub, listed)
	}
}

func TestPublicSlashWarningsFilterKnownUnlistedAndKeepRaw(t *testing.T) {
	reporterKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	reporter := fmt.Sprintf("%x", reporterKey.PubKey().Compressed())
	target := fmt.Sprintf("%x", targetKey.PubKey().Compressed())
	warning := SlashWarningPayload{
		Reporter: reporter, Target: target, Reason: SlashBadProof, Timestamp: time.Now().Unix(),
	}
	for _, tc := range []struct{ role, hidden string }{{"reporter", reporter}, {"target", target}} {
		manager := NewManager(ManagerConfig{})
		manager.slashTracker.addWarning(warning)
		manager.setPeerUnlisted(tc.hidden, true)
		if got := manager.PublicSlashWarnings(); len(got) != 0 {
			t.Fatalf("public warnings exposed known-unlisted %s: %+v", tc.role, got)
		}
		if got := manager.SlashWarnings(); len(got) != 1 {
			t.Fatalf("raw warning accessor lost operator record for %s: %+v", tc.role, got)
		}
	}

	local := NewManager(ManagerConfig{Unlisted: true})
	local.slashTracker.addWarning(warning)
	if got := local.PublicSlashWarnings(); len(got) != 0 {
		t.Fatalf("unlisted node exposed identity-bearing warnings: %+v", got)
	}
	if got := local.SlashWarnings(); len(got) != 1 {
		t.Fatalf("unlisted node raw warning accessor lost record: %+v", got)
	}
}

func TestLiveUnlistedStateWinsAndCapEvictsDisconnectedOldest(t *testing.T) {
	activeKey, _ := ec.NewPrivateKey()
	active := fmt.Sprintf("%x", activeKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{})
	manager.peers[active] = &MeshPeer{IdentityPK: activeKey.PubKey(), admitted: true, unlisted: true}
	manager.updateKnownUnlisted(active, true, time.Unix(1, 0))
	for i := 0; i < maxKnownUnlisted-1; i++ {
		manager.updateKnownUnlisted(fmt.Sprintf("disconnected-%04d", i), true, time.Unix(int64(i+2), 0))
	}
	manager.updateKnownUnlisted("newest", true, time.Unix(maxKnownUnlisted+2, 0))

	manager.knownUnlistedMu.Lock()
	_, activeRetained := manager.knownUnlisted[active]
	_, disconnectedRetained := manager.knownUnlisted["disconnected-0000"]
	manager.knownUnlistedMu.Unlock()
	if !activeRetained || disconnectedRetained {
		t.Fatalf("cap retention active=%v disconnected-oldest=%v", activeRetained, disconnectedRetained)
	}

	liveOnly := NewManager(ManagerConfig{})
	liveOnly.peers[active] = &MeshPeer{IdentityPK: activeKey.PubKey(), admitted: true, unlisted: true}
	if !liveOnly.PeerIsUnlisted(active) {
		t.Fatal("connected peer's live unlisted bit was ignored without a retained entry")
	}
}

func TestKnownUnlistedHeartbeatIsRefusedFromCatchUp(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	callbackCount := 0
	manager := NewManager(ManagerConfig{Store: store, OnEnvelope: func(*envelope.Envelope) { callbackCount++ }})
	manager.setPeerUnlisted(identity, true)
	heartbeat := &envelope.Envelope{
		Type: "data", Topic: "mesh:heartbeat", Payload: `{}`,
		TTL: 300, Timestamp: time.Now().Unix(),
	}
	heartbeat.Sign(key)
	raw, _ := json.Marshal(DataResponsePayload{Topic: "mesh:heartbeat", Envelopes: []*envelope.Envelope{heartbeat}})
	if err := manager.onDataResponseAfterClassRate("relay", nil, raw); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 0 || callbackCount != 0 {
		t.Fatalf("catch-up heartbeat stored=%d callback=%d, want both zero", len(got), callbackCount)
	}
}

func TestLearningBitLinearizesWithConcurrentPresenceIngest(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{Store: store})
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 32; i++ {
		heartbeat := &envelope.Envelope{
			Type: "data", Topic: "mesh:heartbeat", Payload: fmt.Sprintf(`{"sequence":%d}`, i),
			TTL: 300, Timestamp: time.Now().Unix() + int64(i),
		}
		heartbeat.Sign(key)
		raw, _ := heartbeat.Marshal()
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, _ = manager.onDataAfterClassRate("relay", raw, false)
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-start
		manager.setPeerUnlisted(identity, true)
	}()
	close(start)
	workers.Wait()
	if got, _ := store.QueryExactTopicAll("mesh:heartbeat", 0); len(got) != 0 {
		t.Fatalf("concurrent transition retained %d heartbeat records", len(got))
	}
}

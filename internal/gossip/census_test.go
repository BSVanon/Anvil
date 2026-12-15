package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestCensusTagKnownVectorAndRotationInputs(t *testing.T) {
	key, err := ec.PrivateKeyFromHex("0000000000000000000000000000000000000000000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	proto, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	date := time.Date(2026, time.December, 14, 23, 59, 0, 0, time.FixedZone("test", -6*60*60))
	tag, err := createCensusTag(t.Context(), proto, date)
	if err != nil {
		t.Fatal(err)
	}
	const expected = "a289e851bda9340c901e5aa1b45ce9be"
	if tag != expected {
		t.Fatalf("known census vector = %s, want %s", tag, expected)
	}
	again, _ := createCensusTag(t.Context(), proto, date)
	if again != tag || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(tag) {
		t.Fatalf("census tag is not stable lowercase hex: first=%q again=%q", tag, again)
	}
	nextDate, _ := createCensusTag(t.Context(), proto, date.Add(24*time.Hour))
	otherKey, _ := ec.PrivateKeyFromBytes([]byte{2})
	otherWallet, _ := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: otherKey})
	otherTag, _ := createCensusTag(t.Context(), otherWallet, date)
	if nextDate == tag || otherTag == tag {
		t.Fatalf("census tag did not change: tag=%s next_date=%s other_key=%s", tag, nextDate, otherTag)
	}
}

func TestInterestAnnouncementCensusEligibility(t *testing.T) {
	key, _ := ec.PrivateKeyFromBytes([]byte{3})
	now := func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }
	tests := []struct {
		name       string
		cfg        ManagerConfig
		wantCensus bool
		wantHidden bool
	}{
		{"unlisted", ManagerConfig{Unlisted: true, PrivateCensus: true}, true, true},
		{"closed listed", ManagerConfig{AllowedPeers: []string{"member"}, PrivateCensus: true}, false, false},
		{"listed open", ManagerConfig{PrivateCensus: true}, false, false},
		{"opted out", ManagerConfig{Unlisted: true, PrivateCensus: false}, false, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.cfg.Wallet = wallet.NewTestWallet(t, key)
			test.cfg.IdentityKey = key
			test.cfg.censusNow = now
			manager := NewManager(test.cfg)
			t.Cleanup(manager.Stop)
			got := manager.interestAnnouncement("")
			if (got.Census != "") != test.wantCensus || got.Unlisted != test.wantHidden {
				t.Fatalf("announcement=%+v, want census=%v hidden=%v", got, test.wantCensus, test.wantHidden)
			}
		})
	}
}

func TestOnTopicsValidatesAndClearsCensus(t *testing.T) {
	key, _ := ec.PrivateKeyFromBytes([]byte{4})
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{})
	manager.peers[identity] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true}
	valid := "0123456789abcdef0123456789abcdef"
	announce := func(census *string) {
		payload := map[string]any{"prefixes": []string{""}}
		if census != nil {
			payload["census"] = *census
		}
		raw, _ := json.Marshal(payload)
		if err := manager.onTopics(identity, raw); err != nil {
			t.Fatal(err)
		}
	}
	announce(&valid)
	if manager.census.peerTags[identity] != valid {
		t.Fatal("valid census tag was not stored")
	}
	for _, malformed := range []string{valid[:31], "0123456789ABCDEF0123456789ABCDEF", "zz23456789abcdef0123456789abcdef"} {
		announce(&malformed)
		if _, ok := manager.census.peerTags[identity]; ok {
			t.Fatalf("malformed census tag was stored: %q", malformed)
		}
		announce(&valid)
	}
	announce(nil)
	if _, ok := manager.census.peerTags[identity]; ok {
		t.Fatal("announcement without census did not clear the stored tag")
	}
}

func TestRepeatedUnlistedCensusAnnouncementDoesNotPurgeAgain(t *testing.T) {
	key, _ := ec.PrivateKeyFromBytes([]byte{44})
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	manager := NewManager(ManagerConfig{})
	t.Cleanup(manager.Stop)
	manager.peers[identity] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true}
	purges := 0
	manager.SetPresencePurgeHook(func() { purges++ })
	raw, _ := json.Marshal(TopicsPayload{
		Prefixes: []string{""}, Unlisted: true, Census: "0123456789abcdef0123456789abcdef",
	})
	if err := manager.onTopics(identity, raw); err != nil {
		t.Fatal(err)
	}
	if purges != 1 {
		t.Fatalf("first unlisted announcement purges = %d, want 1", purges)
	}
	if err := manager.onTopics(identity, raw); err != nil {
		t.Fatal(err)
	}
	if purges != 1 {
		t.Fatalf("unchanged unlisted reannouncement purges = %d, want 1", purges)
	}
}

func TestPrivateCensusPeersUsesLiveHiddenProjectionAndCap(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	var firstIdentity string
	var firstPeer *MeshPeer
	for i := 0; i < maxPrivatePeers+1; i++ {
		key, _ := ec.PrivateKeyFromBytes([]byte{byte(i + 1), byte(i >> 8)})
		identity := fmt.Sprintf("%x", key.PubKey().Compressed())
		peer := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true, unlisted: true}
		manager.peers[identity] = peer
		manager.census.peerTags[identity] = fmt.Sprintf("%032x", i+1)
		if i == 0 {
			firstIdentity, firstPeer = identity, peer
		}
	}
	visibleKey, _ := ec.PrivateKeyFromBytes([]byte{250, 1})
	visibleID := fmt.Sprintf("%x", visibleKey.PubKey().Compressed())
	manager.peers[visibleID] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: visibleKey.PubKey(), admitted: true}
	unadmittedKey, _ := ec.PrivateKeyFromBytes([]byte{251, 1})
	unadmittedID := fmt.Sprintf("%x", unadmittedKey.PubKey().Compressed())
	manager.peers[unadmittedID] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: unadmittedKey.PubKey(), unlisted: true}
	manager.census.peerTags[unadmittedID] = "00000000000000000000000000000000"

	tags := manager.PrivateCensusPeers()
	if len(tags) != maxPrivatePeers || tags[0] != fmt.Sprintf("%032x", 1) || tags[len(tags)-1] != fmt.Sprintf("%032x", maxPrivatePeers) {
		t.Fatalf("private peers cap/sort = len %d first %q last %q", len(tags), tags[0], tags[len(tags)-1])
	}

	manager.detachPeer(firstPeer, "test_disconnect")
	if _, ok := manager.census.peerTags[firstIdentity]; ok {
		t.Fatal("final disconnect retained a census tag")
	}
	tags = manager.PrivateCensusPeers()
	if len(tags) != maxPrivatePeers || tags[0] != fmt.Sprintf("%032x", 2) || tags[len(tags)-1] != fmt.Sprintf("%032x", maxPrivatePeers+1) {
		t.Fatalf("disconnect did not drop the heartbeat tag: len %d first %q last %q", len(tags), tags[0], tags[len(tags)-1])
	}
	closed := NewManager(ManagerConfig{AllowedPeers: []string{"member"}})
	if got := closed.PrivateCensusPeers(); len(got) != 0 {
		t.Fatalf("closed reporter exposed private_peers: %v", got)
	}
}

func TestCensusDateChangeReannouncesToConnectedPeers(t *testing.T) {
	localKey, _ := ec.PrivateKeyFromBytes([]byte{5})
	remoteKey, _ := ec.PrivateKeyFromBytes([]byte{6})
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	censusNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, localKey), IdentityKey: localKey,
		Unlisted: true, PrivateCensus: true, censusNow: censusNow,
	})
	t.Cleanup(manager.Stop)
	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, localKey), Transport: left})
	remotePeer := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, remoteKey), Transport: right})
	topics := make(chan TopicsPayload, 2)
	remotePeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		msg, err := Decode(payload)
		if err == nil && msg.Type == MsgTopics {
			var announcement TopicsPayload
			if json.Unmarshal(msg.Data, &announcement) == nil {
				topics <- announcement
			}
		}
		return nil
	})
	for _, peer := range []*auth.Peer{localPeer, remotePeer} {
		if err := peer.Start(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = remotePeer.Stop() })
	if _, err := localPeer.GetAuthenticatedSession(t.Context(), remoteKey.PubKey(), 5000); err != nil {
		t.Fatal(err)
	}
	remoteID := fmt.Sprintf("%x", remoteKey.PubKey().Compressed())
	manager.peers[remoteID] = &MeshPeer{Peer: localPeer, IdentityPK: remoteKey.PubKey(), admitted: true}
	if err := manager.sendInterestAnnouncement(localPeer, remoteID); err != nil {
		t.Fatal(err)
	}
	first := <-topics
	nowMu.Lock()
	now = now.Add(24 * time.Hour)
	nowMu.Unlock()
	if !manager.rotateCensusIfNeeded() {
		t.Fatal("UTC date change did not trigger a census reannouncement")
	}
	second := <-topics
	if first.Census == "" || second.Census == "" || first.Census == second.Census {
		t.Fatalf("rotated census announcements = %q then %q", first.Census, second.Census)
	}
	time.Sleep(100 * time.Millisecond)
	manager.mu.RLock()
	homeStarted := manager.peers[remoteID].privateHomeCatchUpStarted
	manager.mu.RUnlock()
	if homeStarted {
		t.Fatal("daily census reannouncement started private-home catch-up")
	}
}

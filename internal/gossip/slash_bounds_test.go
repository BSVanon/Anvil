package gossip

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func slashTestIdentity(t *testing.T) (*ec.PrivateKey, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, fmt.Sprintf("%x", key.PubKey().Compressed())
}

func addTestMeshPeer(m *Manager, identity string, key *ec.PrivateKey) *MeshPeer {
	peer := &MeshPeer{IdentityPK: key.PubKey(), admitted: true, origKey: "target"}
	m.mu.Lock()
	m.peers[identity] = peer
	m.mu.Unlock()
	return peer
}

func TestSlashForgedReportersCannotRemoveTargetAndAreCounted(t *testing.T) {
	m := NewManager(ManagerConfig{MaxSeen: 100})
	defer m.Stop()
	targetKey, target := slashTestIdentity(t)
	_, sender := slashTestIdentity(t)
	peer := addTestMeshPeer(m, target, targetKey)

	for i := 0; i < slashSpamThreshold; i++ {
		_, forged := slashTestIdentity(t)
		warning := SlashWarningPayload{
			Target: target, Reason: SlashGossipSpam, Reporter: forged, Timestamp: int64(i),
		}
		raw, err := json.Marshal(warning)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.onSlashWarning(sender, raw); err != nil {
			t.Fatal(err)
		}
	}

	m.mu.RLock()
	stillPresent := m.peers[target] == peer && !peer.closed
	m.mu.RUnlock()
	if !stillPresent {
		t.Fatal("forged reporters removed the target")
	}
	if got := m.SlashWarningsDropped(); got != slashSpamThreshold {
		t.Fatalf("SlashWarningsDropped() = %d, want %d", got, slashSpamThreshold)
	}
	if got := len(m.slashTracker.activeWarnings(target)); got != 0 {
		t.Fatalf("tracked forged warnings = %d, want 0", got)
	}
}

func TestSlashThreeDistinctDirectPeersRemoveTarget(t *testing.T) {
	m := NewManager(ManagerConfig{MaxSeen: 100})
	defer m.Stop()
	targetKey, target := slashTestIdentity(t)
	peer := addTestMeshPeer(m, target, targetKey)

	for i := 0; i < slashSpamThreshold; i++ {
		_, reporter := slashTestIdentity(t)
		warning := SlashWarningPayload{
			Target: target, Reason: SlashBadProof, Reporter: reporter, Timestamp: int64(i),
		}
		raw, err := json.Marshal(warning)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.onSlashWarning(reporter, raw); err != nil {
			t.Fatal(err)
		}
	}

	m.mu.RLock()
	_, stillPresent := m.peers[target]
	closed := peer.closed
	m.mu.RUnlock()
	if stillPresent || !closed {
		t.Fatal("three distinct direct reporters did not remove the target")
	}
}

type slashRemovalDirectory struct {
	removed []string
}

func (*slashRemovalDirectory) ForEachSHIP(func(identity, domain, nodeName, version, topic string) bool) {
}

func (*slashRemovalDirectory) AddSHIPPeerFromGossip(identity, domain, nodeName, version, topic string) error {
	return nil
}

func (d *slashRemovalDirectory) RemoveSHIPPeerByIdentity(identity string) {
	d.removed = append(d.removed, identity)
}

func TestSlashUppercaseTargetUsesCanonicalIdentity(t *testing.T) {
	targetKey, err := ec.PrivateKeyFromHex(fmt.Sprintf("%064x", 1))
	if err != nil {
		t.Fatal(err)
	}
	target := fmt.Sprintf("%x", targetKey.PubKey().Compressed())
	uppercaseTarget := strings.ToUpper(target)
	directory := &slashRemovalDirectory{}
	m := NewManager(ManagerConfig{MaxSeen: 100, OverlayDir: directory})
	defer m.Stop()
	peer := addTestMeshPeer(m, target, targetKey)

	for i := 0; i < slashSpamThreshold; i++ {
		_, reporter := slashTestIdentity(t)
		warning := SlashWarningPayload{
			Target: uppercaseTarget, Reason: SlashBadProof, Reporter: reporter, Timestamp: int64(i),
		}
		raw, err := json.Marshal(warning)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.onSlashWarning(reporter, raw); err != nil {
			t.Fatal(err)
		}
	}

	m.mu.RLock()
	_, stillPresent := m.peers[target]
	closed := peer.closed
	m.mu.RUnlock()
	if stillPresent || !closed {
		t.Fatal("uppercase target did not remove the lowercase peer identity")
	}
	if len(directory.removed) != 1 || directory.removed[0] != target {
		t.Fatalf("overlay removals = %v, want [%s]", directory.removed, target)
	}
	if _, present := m.SlashWarnings()[uppercaseTarget]; present {
		t.Fatal("slash tracker retained a non-canonical uppercase target")
	}
}

func TestSlashRejectsNonCompressedIdentities(t *testing.T) {
	m := NewManager(ManagerConfig{MaxSeen: 100})
	defer m.Stop()
	_, valid := slashTestIdentity(t)
	tests := []struct {
		sender  string
		warning SlashWarningPayload
	}{
		{sender: valid, warning: SlashWarningPayload{Target: "not-a-key", Reporter: valid, Reason: SlashBadProof}},
		{sender: "not-a-key", warning: SlashWarningPayload{Target: valid, Reporter: "not-a-key", Reason: SlashBadProof}},
	}
	for _, test := range tests {
		raw, err := json.Marshal(test.warning)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.onSlashWarning(test.sender, raw); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(m.SlashWarnings()); got != 0 {
		t.Fatalf("invalid identities created %d slash records, want 0", got)
	}
}

func TestSlashWarningsAreNotRelayed(t *testing.T) {
	m := NewManager(ManagerConfig{MaxSeen: 100})
	defer m.Stop()
	localKey, _ := slashTestIdentity(t)
	remoteKey, remoteIdentity := slashTestIdentity(t)
	_, reporter := slashTestIdentity(t)
	_, target := slashTestIdentity(t)
	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, localKey), Transport: left})
	remotePeer := auth.NewPeer(&auth.PeerOptions{Wallet: wallet.NewTestWallet(t, remoteKey), Transport: right})
	var relayed atomic.Int32
	remotePeer.ListenForGeneralMessages(func(context.Context, *ec.PublicKey, []byte) error {
		relayed.Add(1)
		return nil
	})
	if err := localPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := remotePeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = localPeer.Stop()
		_ = remotePeer.Stop()
	})
	m.mu.Lock()
	m.peers[remoteIdentity] = &MeshPeer{
		Peer: localPeer, IdentityPK: remoteKey.PubKey(), admitted: true,
	}
	m.mu.Unlock()

	warning := SlashWarningPayload{
		Target: target, Reporter: reporter, Reason: SlashBadProof, Timestamp: time.Now().Unix(),
	}
	raw, err := json.Marshal(warning)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.onSlashWarning(reporter, raw); err != nil {
		t.Fatal(err)
	}
	if got := relayed.Load(); got != 0 {
		t.Fatalf("relayed slash warnings = %d, want 0", got)
	}
}

func TestSlashTrackerBoundsUnderGarbageWarnings(t *testing.T) {
	st := newSlashTracker()
	base := time.Now()
	firstTarget := fmt.Sprintf("02%064x", 0)
	newestTarget := fmt.Sprintf("02%064x", 99_999)
	for i := 0; i < 100_000; i++ {
		st.addWarningAt(SlashWarningPayload{
			Target: fmt.Sprintf("02%064x", i), Reporter: fmt.Sprintf("03%064x", i), Reason: SlashGossipSpam,
		}, base.Add(time.Duration(i)))
	}
	st.mu.Lock()
	recordCount := len(st.records)
	orderCount := st.oldest.Len()
	_, firstPresent := st.records[firstTarget]
	_, newestPresent := st.records[newestTarget]
	st.mu.Unlock()
	if recordCount > maxSlashTargets {
		t.Fatalf("slash targets = %d, want <= %d", recordCount, maxSlashTargets)
	}
	if orderCount != recordCount {
		t.Fatalf("slash eviction order = %d, records = %d", orderCount, recordCount)
	}
	if firstPresent {
		t.Fatalf("oldest target %s was not evicted", firstTarget)
	}
	if !newestPresent {
		t.Fatalf("newest target %s was evicted", newestTarget)
	}

	target := fmt.Sprintf("02%064x", 100_001)
	for i := 0; i < 100; i++ {
		st.addWarningAt(SlashWarningPayload{
			Target: target, Reporter: fmt.Sprintf("03%064x", i), Reason: SlashBadProof,
		}, base.Add(time.Hour))
	}
	if got := len(st.activeWarnings(target)); got > maxSlashWarningsPerTarget {
		t.Fatalf("warnings for one target = %d, want <= %d", got, maxSlashWarningsPerTarget)
	}
}

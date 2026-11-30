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
)

func addSlashRecordingPeer(t *testing.T, manager *Manager, localKey, remoteKey *ec.PrivateKey) (string, <-chan []byte) {
	t.Helper()
	left, right := newMemoryHomeTransportPair()
	sender := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	receiver := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, remoteKey), Transport: right})
	received := make(chan []byte, 4)
	receiver.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	if err := sender.Start(); err != nil {
		t.Fatal(err)
	}
	if err := receiver.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sender.Stop()
		_ = receiver.Stop()
	})
	identity := fmt.Sprintf("%x", remoteKey.PubKey().Compressed())
	manager.mu.Lock()
	manager.peers[identity] = &MeshPeer{Peer: sender, IdentityPK: remoteKey.PubKey(), admitted: true}
	manager.mu.Unlock()
	return identity, received
}

func TestUnlistedSlashTargetsOnlyExplicitAllowedPeers(t *testing.T) {
	localKey, _ := ec.NewPrivateKey()
	memberKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	member := fmt.Sprintf("%x", memberKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey,
		AllowedPeers: []string{member}, Unlisted: true,
	})
	_, memberMessages := addSlashRecordingPeer(t, manager, localKey, memberKey)
	_, openMessages := addSlashRecordingPeer(t, manager, localKey, openKey)
	targetKey, _ := ec.NewPrivateKey()
	manager.broadcastSlashWarning(fmt.Sprintf("%x", targetKey.PubKey().Compressed()), SlashGossipSpam, "member-only")

	select {
	case <-memberMessages:
	case <-time.After(time.Second):
		t.Fatal("explicit allowed peer did not receive local-unlisted slash warning")
	}
	select {
	case payload := <-openMessages:
		t.Fatalf("open peer received local-unlisted slash warning: %x", payload)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestKnownUnlistedSlashIsLocalAndPermanentlyHidden(t *testing.T) {
	localKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	target := fmt.Sprintf("%x", targetKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey})
	_, messages := addSlashRecordingPeer(t, manager, localKey, openKey)
	manager.setPeerUnlisted(target, true)
	manager.broadcastSlashWarning(target, SlashGossipSpam, "hidden target")

	select {
	case payload := <-messages:
		t.Fatalf("known-unlisted slash warning was broadcast: %x", payload)
	case <-time.After(100 * time.Millisecond):
	}
	if raw := manager.SlashWarnings(); len(raw[target]) != 1 {
		t.Fatalf("known-unlisted slash warning was not retained locally: %+v", raw)
	}
	if public := manager.PublicSlashWarnings(); len(public) != 0 {
		t.Fatalf("known-unlisted slash warning remained public: %+v", public)
	}
}

func TestKnownUnlistedReporterSlashIsNotBroadcast(t *testing.T) {
	localKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	localIdentity := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	manager := NewManager(ManagerConfig{Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey})
	_, messages := addSlashRecordingPeer(t, manager, localKey, openKey)
	manager.setPeerUnlisted(localIdentity, true)
	manager.broadcastSlashWarning(fmt.Sprintf("%x", targetKey.PubKey().Compressed()), SlashGossipSpam, "hidden reporter")

	select {
	case payload := <-messages:
		t.Fatalf("slash warning from known-unlisted reporter was broadcast: %x", payload)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestListedSlashStillBroadcastsToOpenPeer(t *testing.T) {
	localKey, _ := ec.NewPrivateKey()
	openKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	manager := NewManager(ManagerConfig{Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey})
	_, messages := addSlashRecordingPeer(t, manager, localKey, openKey)
	manager.broadcastSlashWarning(fmt.Sprintf("%x", targetKey.PubKey().Compressed()), SlashGossipSpam, "listed default")

	select {
	case <-messages:
	case <-time.After(time.Second):
		t.Fatal("listed node stopped broadcasting slash warnings to open peers")
	}
}

func TestSlashIngestRefusesKnownUnlistedNames(t *testing.T) {
	manager := NewManager(ManagerConfig{})
	knownKey, _ := ec.NewPrivateKey()
	listedKey, _ := ec.NewPrivateKey()
	targetKey, _ := ec.NewPrivateKey()
	known := fmt.Sprintf("%x", knownKey.PubKey().Compressed())
	listed := fmt.Sprintf("%x", listedKey.PubKey().Compressed())
	target := fmt.Sprintf("%x", targetKey.PubKey().Compressed())
	manager.setPeerUnlisted(known, true)

	for _, warning := range []SlashWarningPayload{
		{Reporter: known, Target: target, Reason: SlashBadProof, Timestamp: 1},
		{Reporter: listed, Target: known, Reason: SlashBadProof, Timestamp: 2},
	} {
		raw, _ := json.Marshal(warning)
		if err := manager.onSlashWarning(warning.Reporter, raw); err != nil {
			t.Fatal(err)
		}
	}
	if raw := manager.SlashWarnings(); len(raw) != 0 {
		t.Fatalf("slash ingest retained known-unlisted identity: %+v", raw)
	}
	if manager.SlashWarningsDropped() != 2 {
		t.Fatalf("known-unlisted slash drop count = %d, want 2", manager.SlashWarningsDropped())
	}
}

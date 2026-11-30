package gossip

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func TestPublicHiddenRecordsSurviveKnownUnlistedTTL(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	log, err := NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	localKey, _ := ec.NewPrivateKey()
	subjectKey, _ := ec.NewPrivateKey()
	otherKey, _ := ec.NewPrivateKey()
	subject := fmt.Sprintf("%x", subjectKey.PubKey().Compressed())
	other := fmt.Sprintf("%x", otherKey.PubKey().Compressed())
	endpoint := "wss://retained.invalid/mesh"
	manager := NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), IdentityKey: localKey, ConnectionLog: log,
	})
	manager.knownUnlistedNow = func() time.Time { return now }

	manager.recordConnectionEvent(ConnectionEvent{Event: "identified", Identity: subject, Endpoint: endpoint})
	manager.slashTracker.addWarning(SlashWarningPayload{
		Reporter: subject, Target: other, Reason: SlashBadProof, Timestamp: now.Unix(),
	})
	manager.setPeerUnlisted(subject, true)
	manager.recordConnectionEvent(ConnectionEvent{Event: "disconnected", Identity: subject, Endpoint: endpoint})
	manager.broadcastSlashWarning(subject, SlashGossipSpam, "retained visibility")

	now = now.Add(knownUnlistedTTL + time.Second)
	if manager.PeerIsUnlisted(subject) {
		t.Fatal("clock-controlled known-unlisted entry did not expire")
	}
	if public := manager.RecentPublicConnections(20); len(public) != 0 {
		t.Fatalf("public connection history reappeared after known-set TTL: %+v", public)
	}
	if public := manager.PublicSlashWarnings(); len(public) != 0 {
		t.Fatalf("public slash history reappeared after known-set TTL: %+v", public)
	}
	listedReporterKey, _ := ec.NewPrivateKey()
	listedReporter := fmt.Sprintf("%x", listedReporterKey.PubKey().Compressed())
	manager.recordConnectionEvent(ConnectionEvent{Event: "reidentified", Identity: subject, Endpoint: endpoint})
	newWarning := SlashWarningPayload{
		Reporter: listedReporter, Target: subject, Reason: SlashBadProof, Timestamp: now.Unix(),
	}
	rawWarning, _ := json.Marshal(newWarning)
	if err := manager.onSlashWarning(listedReporter, rawWarning); err != nil {
		t.Fatal(err)
	}
	if public := manager.RecentPublicConnections(20); len(public) != 1 || public[0].Event != "reidentified" {
		t.Fatalf("known-set TTL did not govern future connection ingest: %+v", public)
	}
	if public := manager.PublicSlashWarnings(); len(public[subject]) != 1 || public[subject][0].Reporter != listedReporter {
		t.Fatalf("known-set TTL did not govern future slash ingest: %+v", public)
	}
	connections := manager.RecentConnections(20)
	if len(connections) != 3 || !connections[0].publicHidden || !connections[1].publicHidden || connections[2].publicHidden {
		t.Fatalf("operator connection history lost retained hidden flags: %+v", connections)
	}
	if raw := manager.SlashWarnings(); len(raw) != 2 {
		t.Fatalf("operator slash view lost retained records: %+v", raw)
	}
}

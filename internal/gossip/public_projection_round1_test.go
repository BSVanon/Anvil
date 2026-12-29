package gossip

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/logaddr"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func projectionIdentity(t *testing.T) (*ec.PrivateKey, string) {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, fmt.Sprintf("%x", key.PubKey().Compressed())
}

func TestHeartbeatPublicationUsesPublicPeerView(t *testing.T) {
	localKey, local := projectionIdentity(t)
	_, published := projectionIdentity(t)
	_, private := projectionIdentity(t)
	manager := NewManager(ManagerConfig{IdentityKey: localKey, Classes: []PeerClass{
		{Name: "published", Peers: []string{published}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
		{Name: "private", Peers: []string{private}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	if !manager.HeartbeatFilteringActive() {
		t.Fatal("private class did not activate heartbeat filtering")
	}
	for identity, want := range map[string]bool{local: true, published: true, private: false} {
		env := &envelope.Envelope{Topic: "mesh:heartbeat", Pubkey: identity}
		if got := manager.PublicEnvelopeAllowed(env); got != want {
			t.Errorf("heartbeat signer %s allowed = %t, want %t", identity, got, want)
		}
	}
	app := &envelope.Envelope{Topic: "app:data", Pubkey: private}
	if !manager.PublicEnvelopeAllowed(app) {
		t.Fatal("publication projection changed the documented app-envelope read boundary")
	}

	closed := NewManager(ManagerConfig{IdentityKey: localKey, AllowedPeers: []string{published}})
	if !closed.HeartbeatFilteringActive() || closed.PublicEnvelopeAllowed(&envelope.Envelope{Topic: "mesh:heartbeat", Pubkey: published}) {
		t.Fatal("closed member heartbeat remained public")
	}
	if !closed.PublicEnvelopeAllowed(&envelope.Envelope{Topic: "mesh:heartbeat", Pubkey: local}, envelope.MemberOrigin()) {
		t.Fatal("self heartbeat was hidden in closed mode")
	}
}

func TestPublicPeerExchangeAndSlashCountsUseProjection(t *testing.T) {
	_, published := projectionIdentity(t)
	_, private := projectionIdentity(t)
	_, target := projectionIdentity(t)
	manager := NewManager(ManagerConfig{PeerExchange: true, Classes: []PeerClass{
		{Name: "published", Peers: []string{published, target}, ReceiveTopics: []string{"public:"}, Exposure: "public"},
		{Name: "private", Peers: []string{private}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	manager.pex.candidates[published] = &peerCandidate{Identity: published, Floor: envelope.EgressPublicOK}
	manager.pex.candidates[private] = &peerCandidate{Identity: private, Floor: envelope.EgressPublicOK}
	status := manager.PublicPeerExchangeStatus(manager.PublicPeerView())
	if status.Candidates != 1 {
		t.Fatalf("public PEX candidates = %d, want 1", status.Candidates)
	}

	now := time.Now().Unix()
	manager.slashTracker.addWarning(SlashWarningPayload{Target: target, Reporter: published, Reason: SlashBadProof, Timestamp: now})
	manager.slashTracker.addWarning(SlashWarningPayload{Target: private, Reporter: published, Reason: SlashBadProof, Timestamp: now})
	manager.slashTracker.addWarning(SlashWarningPayload{Target: target, Reporter: private, Reason: SlashBadProof, Timestamp: now})
	warnings := manager.PublicSlashWarnings()
	if len(warnings) != 1 || len(warnings[target]) != 1 || warnings[target][0].Reporter != published {
		t.Fatalf("public slash warnings = %#v, want only published target/reporter", warnings)
	}

	closed := NewManager(ManagerConfig{AllowedPeers: []string{published}, PeerExchange: true})
	closed.pex.candidates[published] = &peerCandidate{Identity: published, Floor: envelope.EgressMembersOnly}
	closed.slashTracker.addWarning(SlashWarningPayload{Target: target, Reporter: published, Reason: SlashBadProof, Timestamp: now})
	if got := closed.PublicPeerExchangeStatus(closed.PublicPeerView()).Candidates; got != 0 {
		t.Fatalf("closed public PEX candidates = %d, want 0", got)
	}
	if got := closed.PublicSlashWarnings(); len(got) != 0 {
		t.Fatalf("closed public slash warnings = %#v, want none", got)
	}
}

func TestRecentPublicConnectionsCorrelateByConnection(t *testing.T) {
	previous := logaddr.Current()
	logaddr.SetMode(logaddr.Full)
	t.Cleanup(func() { logaddr.SetMode(previous) })
	_, published := projectionIdentity(t)
	_, private := projectionIdentity(t)
	log, err := NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(ManagerConfig{ConnectionLog: log, Classes: []PeerClass{
		{Name: "private", Peers: []string{private}, ReceiveTopics: []string{"private:"}, Exposure: "private"},
	}})
	const timestamp = "2026-01-02T03:04:05Z"
	log.Record(ConnectionEvent{Timestamp: timestamp, Direction: "outbound", Event: "connected", Endpoint: "wss://same.invalid/mesh", PeerCount: 1, connectionID: 1})
	log.Record(ConnectionEvent{Timestamp: timestamp, Direction: "inbound", Event: "connected", Endpoint: "wss://same.invalid/mesh", PeerCount: 2, connectionID: 2})
	log.Record(ConnectionEvent{Timestamp: timestamp, Direction: "outbound", Event: "identified", Endpoint: "wss://same.invalid/mesh", Identity: published, PeerCount: 2, connectionID: 1})
	log.Record(ConnectionEvent{Timestamp: timestamp, Direction: "inbound", Event: "connected", Endpoint: "wss://same.invalid/mesh", PeerCount: 3, connectionID: 3})
	log.Record(ConnectionEvent{Timestamp: timestamp, Direction: "inbound", Event: "identified", Endpoint: "wss://same.invalid/mesh", Identity: private, PeerCount: 3, connectionID: 3})

	got := manager.RecentPublicConnections(20)
	if len(got) != 2 || got[0].Event != "connected" || got[1].Identity != published {
		t.Fatalf("public connection history = %+v, want authenticated published connection pair", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "peer_count") || strings.Contains(string(encoded), private) {
		t.Fatalf("public connection JSON leaked count or private identity: %s", encoded)
	}
	want := `[{"timestamp":"2026-01-02T03:04:05Z","direction":"outbound","event":"connected","endpoint":"same.invalid"},{"timestamp":"2026-01-02T03:04:05Z","direction":"outbound","event":"identified","endpoint":"same.invalid","identity":"` + published + `"}]`
	if string(encoded) != want {
		t.Fatalf("open public history shape changed:\n got %s\nwant %s", encoded, want)
	}
}

package api

import (
	"maps"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestMeshPeerIdentitiesUsesLivePeersAndSignedHeartbeats(t *testing.T) {
	local := newPrivateCensusTestNode(t, 121, nil)
	live := newPrivateCensusTestNode(t, 122, nil)
	srv := local.apiServer(t, "local")
	local.connect(t, live)
	key, heartbeat := topologyKey(t)
	_, directoryOnly := topologyKey(t)
	if err := local.dir.AddSHIPPeerFromGossip(directoryOnly, "https://directory.invalid", "directory", "1", "tm_example"); err != nil {
		t.Fatal(err)
	}
	env := signedTopologyEnvelope(t, key, heartbeatTopic, `{"node":"heartbeat"}`, time.Now().Unix())
	if err := local.store.IngestFrom(env, envelope.OpenOrigin()); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct{}{live.identity: {}, heartbeat: {}}
	if got := srv.MeshPeerIdentities(); !maps.Equal(got, want) {
		t.Fatalf("mesh identities = %v, want only the live peer and heartbeat signer %v", got, want)
	}
}

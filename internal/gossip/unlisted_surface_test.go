package gossip_test

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/pkg/brc"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const (
	surfaceTopic    = "surface:data"
	surfacePayload  = "relayed-payload-sentinel"
	surfaceEndpoint = "wss://hidden.invalid/mesh"
	localEndpoint   = "https://local-hidden.invalid"
)

type unlistedSurfaceFixture struct {
	server           *api.Server
	manager          *gossip.Manager
	store            *envelope.Store
	directory        *overlay.Directory
	identity         string
	aliases          []string
	hiddenEndpoints  []string
	visibleIdentity  string
	contentOrigin    string
	directoryOrigin  string
	beefTxID         string
	headerHash       string
	localIdentity    string
	heartbeat        *envelope.Envelope
	visibleHeartbeat *envelope.Envelope
	overlay          surfaceOverlayFixture
}

func TestUnlistedPresenceSurfaceSweep(t *testing.T) {
	t.Run("known remote identity", func(t *testing.T) {
		fixture := newUnlistedSurfaceFixture(t, false)
		assertRemotePresencePurged(t, fixture)
		if err := fixture.store.Ingest(fixture.heartbeat); err != nil {
			t.Fatal(err)
		}
		if err := fixture.store.Ingest(fixture.visibleHeartbeat); err != nil {
			t.Fatal(err)
		}
		assertHeartbeatPresenceReads(t, fixture)
		runPublicRouteSweep(t, fixture)
	})
	t.Run("local node", func(t *testing.T) {
		fixture := newUnlistedSurfaceFixture(t, true)
		assertLocalPresenceSurfaces(t, fixture)
		assertHeartbeatPresenceReads(t, fixture)
		assertRelayedEnvelopeServed(t, fixture)
	})
}

func newUnlistedSurfaceFixture(t *testing.T, localUnlisted bool) *unlistedSurfaceFixture {
	t.Helper()
	subjectKey, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", subjectKey.PubKey().Compressed())
	aliases := []string{
		identity,
		strings.ToUpper(identity),
		fmt.Sprintf("%x", subjectKey.PubKey().Uncompressed()),
		strings.ToUpper(fmt.Sprintf("%x", subjectKey.PubKey().Uncompressed())),
	}
	visibleKey, _ := ec.NewPrivateKey()
	visibleIdentity := fmt.Sprintf("%x", visibleKey.PubKey().Compressed())
	localKey, _ := ec.NewPrivateKey()
	localIdentity := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	hiddenEndpoints := []string{surfaceEndpoint}

	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	directory, err := overlay.NewDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	connectionLog, err := gossip.NewConnectionLog(t.TempDir()+"/connections.jsonl", 20)
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string(nil)
	if localUnlisted {
		allowed = []string{identity}
	}
	manager := gossip.NewManager(gossip.ManagerConfig{
		Store: store, OverlayDir: directory, ConnectionLog: connectionLog,
		PeerExchange: true, MaxExchangePeers: 2, AllowedPeers: allowed, Unlisted: localUnlisted,
		IdentityKey: localKey,
	})
	t.Cleanup(manager.Stop)
	gossip.ExportUnlistedTestAddPeer(manager, identity, subjectKey.PubKey(), surfaceEndpoint)

	now := time.Now().Unix()
	heartbeat := signedSurfaceEnvelope(subjectKey, "mesh:heartbeat", `{"mesh_url":"`+surfaceEndpoint+`"}`, now)
	visibleHeartbeat := signedSurfaceEnvelope(visibleKey, "mesh:heartbeat", `{"mesh_url":"https://visible.invalid"}`, now+1)
	dataKey := visibleKey
	if localUnlisted {
		dataKey = subjectKey
	}
	data := signedSurfaceEnvelope(dataKey, surfaceTopic, `{"value":"`+surfacePayload+`"}`, now+1)
	data.Durable = true
	data.Sign(dataKey)
	identityRecord := signedSurfaceEnvelope(visibleKey, "identity:"+visibleIdentity, `{"name":"visible"}`, now+2)
	for _, env := range []*envelope.Envelope{heartbeat, data, identityRecord} {
		if err := store.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}
	gossip.ExportUnlistedTestObserveAdvert(manager, heartbeat)
	if err := directory.AddSHIPPeerFromGossip(aliases[3], surfaceEndpoint, "hidden", "1", "surface:overlay"); err != nil {
		t.Fatal(err)
	}
	slapScript, _, err := brc.BuildSLAPScript(subjectKey, surfaceEndpoint, "SHIP")
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.AddSLAPProvider(&overlay.ProviderEntry{
		IdentityPub: aliases[3], Domain: surfaceEndpoint, Provider: "SHIP", TxID: "surface",
	}, slapScript); err != nil {
		t.Fatal(err)
	}
	if localUnlisted {
		if err := overlay.Bootstrap(directory, localKey, localEndpoint, "hidden", "1", []string{"surface:overlay"}, slog.Default()); err != nil {
			t.Fatal(err)
		}
	}
	connectionLog.Record(gossip.ConnectionEvent{Event: "identified", Identity: identity, Endpoint: surfaceEndpoint})
	targetKey, _ := ec.NewPrivateKey()
	gossip.ExportUnlistedTestAddSlash(manager, gossip.SlashWarningPayload{
		Reporter: identity, Target: fmt.Sprintf("%x", targetKey.PubKey().Compressed()),
		Reason: gossip.SlashBadProof, Timestamp: now,
	})

	headerStore, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	overlayFixture := newSurfaceOverlayFixture(t, headerStore)
	proofStore, err := spv.NewProofStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proofStore.Close() })
	beefTxID := seedSurfaceBEEF(t, proofStore, overlayFixture.tagged.Beef)
	contentSource, contentOrigin, directoryOrigin := newSurfaceContentSource(t)
	seedSurfaceCatalog(t, store, visibleKey, contentOrigin, now+3)
	headerHash, err := headerStore.HashAtHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	server := api.NewServer(api.ServerConfig{
		HeaderStore: headerStore, ProofStore: proofStore, EnvelopeStore: store, OverlayDir: directory,
		Validator: spv.NewValidator(headerStore), Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, slog.Default()),
		GossipMgr: manager, IdentityPub: fmt.Sprintf("%x", localKey.PubKey().Compressed()), NodeName: "node",
		ExplorerOrigin: contentOrigin, P2PTxSource: contentSource, Watcher: mempool.NewWatcher(nil, slog.Default()),
		ProofFetcher: surfaceProofFetcher{},
	})
	overlayFixture.register(server.Mux(), server.CorsWrap)

	fixture := &unlistedSurfaceFixture{
		server: server, manager: manager, store: store, directory: directory,
		identity: identity, aliases: aliases, hiddenEndpoints: hiddenEndpoints, visibleIdentity: visibleIdentity,
		contentOrigin: contentOrigin, directoryOrigin: directoryOrigin, beefTxID: beefTxID, headerHash: headerHash.String(),
		localIdentity: localIdentity, heartbeat: heartbeat, visibleHeartbeat: visibleHeartbeat, overlay: overlayFixture,
	}
	assertSurfaceFixtureSeeded(t, fixture)
	warm := httptest.NewRecorder()
	server.Handler().ServeHTTP(warm, httptest.NewRequest(http.MethodGet, "/mesh/status", nil))
	if warm.Code != http.StatusOK || !localUnlisted && !strings.Contains(warm.Body.String(), "mesh:heartbeat") {
		t.Fatalf("mesh/status cache warm failed: %d %s", warm.Code, warm.Body.String())
	}
	if !localUnlisted {
		gossip.ExportUnlistedTestSetPeer(manager, identity, true)
	}
	return fixture
}

func signedSurfaceEnvelope(key *ec.PrivateKey, topic, payload string, timestamp int64) *envelope.Envelope {
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: payload, TTL: 300, Timestamp: timestamp}
	env.Sign(key)
	return env
}

func seedSurfaceCatalog(t *testing.T, store *envelope.Store, key *ec.PrivateKey, origin string, timestamp int64) {
	t.Helper()
	for i, name := range []string{"sweep"} {
		env := signedSurfaceEnvelope(key, "anvil:catalog", fmt.Sprintf(`{"name":%q,"content_origin":%q}`, name, origin), timestamp+int64(i))
		if err := store.Ingest(env); err != nil {
			t.Fatal(err)
		}
	}
}

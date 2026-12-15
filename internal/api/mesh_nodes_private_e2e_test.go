package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type privateCensusTestNode struct {
	key      *ec.PrivateKey
	identity string
	store    *envelope.Store
	dir      *overlay.Directory
	manager  *gossip.Manager
	mesh     *httptest.Server
	marker   byte
}

func newPrivateCensusTestNode(t *testing.T, scalar byte, configure func(*gossip.ManagerConfig)) *privateCensusTestNode {
	t.Helper()
	key, _ := ec.PrivateKeyFromBytes([]byte{scalar})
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
	connectionLog, err := gossip.NewConnectionLog(filepath.Join(t.TempDir(), "mesh", "connections.jsonl"), 50)
	if err != nil {
		t.Fatal(err)
	}
	cfg := gossip.ManagerConfig{
		Wallet: wallet.NewTestWallet(t, key), Store: store, OverlayDir: directory,
		ConnectionLog: connectionLog, IdentityKey: key, LocalInterests: []string{""}, MaxSeen: 1000,
	}
	if configure != nil {
		configure(&cfg)
	}
	manager := gossip.NewManager(cfg)
	t.Cleanup(manager.Stop)
	mesh := httptest.NewServer(manager.MeshHandler())
	t.Cleanup(mesh.Close)
	return &privateCensusTestNode{
		key: key, identity: fmt.Sprintf("%x", key.PubKey().Compressed()),
		store: store, dir: directory, manager: manager, mesh: mesh, marker: scalar,
	}
}

func (n *privateCensusTestNode) connect(t *testing.T, peer *privateCensusTestNode) {
	t.Helper()
	if err := n.manager.ConnectPeer(t.Context(), "ws"+strings.TrimPrefix(peer.mesh.URL, "http")); err != nil {
		t.Fatal(err)
	}
}

func (n *privateCensusTestNode) apiServer(t *testing.T, name string) *Server {
	t.Helper()
	server := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.EnvelopeStore = n.store
		cfg.OverlayDir = n.dir
		cfg.GossipMgr = n.manager
		cfg.IdentityPub = n.identity
		cfg.NodeName = name
		cfg.Watcher = mempool.NewWatcher(nil, slog.Default())
		cfg.SpentChecker = privateCensusSpentChecker(func(context.Context, string) (spendwatch.DetailedResult, error) {
			return spendwatch.DetailedResult{
				Status: spendwatch.StatusUnknown, Reason: spendwatch.ReasonSourceNotFound, CheckedAt: time.Now().UTC(),
			}, nil
		})
	})
	n.manager.SetOnEnvelopeHook(server.NotifyEnvelope)
	storageStore, _ := newStorageTestStore(t, nil)
	server.SetStorage(storageStore, storageStore.Options())
	t.Cleanup(server.Close)
	return server
}

func (n *privateCensusTestNode) publishHeartbeat() {
	private := n.heartbeatPrivacyValues()
	publisher := feeds.NewPublisher(n.key, n.store, n.manager.BroadcastHeartbeat, private.node, private.version, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	publisher.RunHeartbeat(ctx, time.Minute, feeds.HeartbeatSources{
		HeightFn:       func() uint32 { return private.height },
		PeersFn:        func() int { return n.manager.PublicPeerView().Count },
		TopicsFn:       func() map[string]int { return map[string]int{private.topic: 1} },
		MeshURLFn:      func() string { return private.meshURL },
		APIURLFn:       func() string { return private.apiURL },
		PrivatePeersFn: n.manager.PrivateCensusPeers,
	})
}

func (n *privateCensusTestNode) heartbeatPrivacyValues() privateHeartbeatPrivacyValues {
	marker := fmt.Sprintf("%d", n.marker)
	return privateHeartbeatPrivacyValues{
		identity: n.identity,
		node:     "private-node-" + marker,
		version:  "private-version-" + marker,
		height:   900000000 + uint32(n.marker),
		topic:    "private:topic:" + marker,
		meshURL:  "wss://192.0.2." + marker + "/private-mesh",
		apiURL:   "https://private-" + marker + ".invalid",
		ip:       "192.0.2." + marker,
	}
}

func waitForMeshNodes(t *testing.T, server *Server, accept func(meshPrivateResponse) bool) meshPrivateResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response := meshNodesResponse(t, server)
		if accept(response) {
			return response
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for /mesh/nodes: %+v", response)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForPeerCount(t *testing.T, manager *gossip.Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for manager.PeerCount() != want {
		if time.Now().After(deadline) {
			t.Fatalf("peer count = %d, want %d", manager.PeerCount(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForPrivateTags(t *testing.T, manager *gossip.Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(manager.PrivateCensusPeers()) != want {
		if time.Now().After(deadline) {
			t.Fatalf("private census tags = %d, want %d", len(manager.PrivateCensusPeers()), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForInterest(t *testing.T, manager *gossip.Manager, identity string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := manager.Interests()[identity]; ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("manager did not receive interests from %s", identity)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPrivateCensusPublicGETSweepConnectedAndDisconnected(t *testing.T) {
	listed := newPrivateCensusTestNode(t, 61, nil)
	unlisted := newPrivateCensusTestNode(t, 62, func(cfg *gossip.ManagerConfig) {
		cfg.Unlisted = true
		cfg.PrivateCensus = true
		cfg.AllowedPeers = []string{listed.identity}
	})
	unlisted.connect(t, listed)
	waitForInterest(t, unlisted.manager, listed.identity)
	server := listed.apiServer(t, "listed")

	unlisted.publishHeartbeat()
	localHeartbeats, err := unlisted.store.QueryExactTopicAll("mesh:heartbeat", 0)
	if err != nil || len(localHeartbeats) != 1 {
		t.Fatalf("unlisted heartbeat publisher stored %d heartbeat(s), error=%v", len(localHeartbeats), err)
	}
	if sent := unlisted.manager.Activity().EnvsSent; sent == 0 {
		t.Fatal("unlisted heartbeat publisher did not send to its allowed listed peer")
	}
	time.Sleep(50 * time.Millisecond)
	listedHeartbeats, err := listed.store.QueryExactTopicAll("mesh:heartbeat", 0)
	if err != nil || len(listedHeartbeats) != 0 {
		t.Fatalf("listed receiver retained %d unlisted heartbeat(s), error=%v", len(listedHeartbeats), err)
	}
	response := waitForMeshNodes(t, server, func(response meshPrivateResponse) bool {
		return response.PrivateCount == 1
	})
	if len(response.PrivateNodes) != 1 || fmt.Sprint(response.PrivateNodes[0].Linked) != "["+listed.identity+"]" {
		t.Fatalf("connected private census = %+v", response.PrivateNodes)
	}
	assertRegisteredPublicGETsHideIdentity(t, server, unlisted)

	unlisted.manager.Stop()
	waitForPeerCount(t, listed.manager, 0)
	assertRegisteredPublicGETsHideIdentity(t, server, unlisted)
}

func TestPrivateCensusPurgesHeartbeatAcceptedBeforeUnlistedAnnouncement(t *testing.T) {
	listed := newPrivateCensusTestNode(t, 68, nil)
	listedU := newPrivateCensusTestNode(t, 69, nil)
	listedU.connect(t, listed)
	waitForInterest(t, listedU.manager, listed.identity)
	server := listed.apiServer(t, "listed")

	listedU.publishHeartbeat()
	waitForStoredHeartbeats(t, listed.store, 1)
	before := servePrivacyGET(t, server, "/data?topic=mesh:heartbeat")
	if before.code != 200 || !strings.Contains(strings.ToLower(before.body), listedU.identity) {
		t.Fatalf("listed heartbeat fixture was not publicly readable: code=%d body=%s", before.code, before.body)
	}
	for _, sentinel := range listedU.heartbeatPrivacyValues().sentinels() {
		if !strings.Contains(strings.ToLower(before.body), strings.ToLower(sentinel)) {
			t.Fatalf("listed heartbeat fixture did not carry %q: %s", sentinel, before.body)
		}
	}

	listedU.manager.Stop()
	waitForPeerCount(t, listed.manager, 0)
	unlistedU := newPrivateCensusTestNode(t, 69, func(cfg *gossip.ManagerConfig) {
		cfg.Unlisted = true
		cfg.PrivateCensus = true
		cfg.AllowedPeers = []string{listed.identity}
	})
	unlistedU.connect(t, listed)
	waitForPrivateTags(t, listed.manager, 1)
	waitForStoredHeartbeats(t, listed.store, 0)

	private := unlistedU.heartbeatPrivacyValues()
	after := servePrivacyGET(t, server, "/data?topic=mesh:heartbeat")
	if after.code != http.StatusOK {
		t.Fatalf("GET /data after unlisted announcement returned %d: %s", after.code, after.body)
	}
	assertPrivacyResponse(t, "GET /data?topic=mesh:heartbeat", after, private)
	exercisePrivacyStreamGET(t, server, unlistedU, "GET /data/subscribe", "/data/subscribe?topic=mesh:heartbeat")

	response := waitForMeshNodes(t, server, func(response meshPrivateResponse) bool {
		return response.PrivateCount == 1
	})
	for _, node := range response.Nodes {
		if node.Identity == unlistedU.identity {
			t.Fatalf("/mesh/nodes named U after its unlisted announcement: %+v", node)
		}
	}
	if len(response.PrivateNodes) != 1 || fmt.Sprint(response.PrivateNodes[0].Linked) != "["+listed.identity+"]" {
		t.Fatalf("/mesh/nodes did not count U only anonymously: %+v", response)
	}
}

func waitForStoredHeartbeats(t *testing.T, store *envelope.Store, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		heartbeats, err := store.QueryExactTopicAll("mesh:heartbeat", 0)
		if err == nil && len(heartbeats) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored heartbeats = %d, want %d (error=%v)", len(heartbeats), want, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPrivateCensusThreeNodeRelayCountsUnlistedOnce(t *testing.T) {
	listed := newPrivateCensusTestNode(t, 63, nil)
	unlisted := newPrivateCensusTestNode(t, 64, func(cfg *gossip.ManagerConfig) {
		cfg.Unlisted = true
		cfg.PrivateCensus = true
		cfg.AllowedPeers = []string{listed.identity}
	})
	observer := newPrivateCensusTestNode(t, 65, nil)
	unlisted.connect(t, listed)
	waitForPrivateTags(t, listed.manager, 1)
	listed.connect(t, observer)
	waitForInterest(t, listed.manager, observer.identity)
	server := observer.apiServer(t, "observer")
	listed.publishHeartbeat()
	localHeartbeats, err := listed.store.QueryExactTopicAll("mesh:heartbeat", 0)
	if err != nil || len(localHeartbeats) != 1 {
		t.Fatalf("listed heartbeat publisher stored %d heartbeat(s), error=%v", len(localHeartbeats), err)
	}
	if sent := listed.manager.Activity().EnvsSent; sent == 0 {
		t.Fatal("listed heartbeat publisher did not send to the interested observer")
	}
	response := waitForMeshNodes(t, server, func(response meshPrivateResponse) bool {
		return response.PrivateCount == 1
	})
	if len(response.PrivateNodes) != 1 || fmt.Sprint(response.PrivateNodes[0].Linked) != "["+listed.identity+"]" {
		t.Fatalf("relayed private census = %+v", response.PrivateNodes)
	}
	for _, node := range response.Nodes {
		if node.Identity == unlisted.identity {
			t.Fatalf("observer listed unlisted identity: %+v", node)
		}
	}
}

func TestPrivateCensusClosedListedNodeStaysNamed(t *testing.T) {
	listed := newPrivateCensusTestNode(t, 66, nil)
	closedListed := newPrivateCensusTestNode(t, 67, func(cfg *gossip.ManagerConfig) {
		cfg.PrivateCensus = true
		cfg.AllowedPeers = []string{listed.identity}
	})
	closedListed.connect(t, listed)
	server := listed.apiServer(t, "listed")
	response := waitForMeshNodes(t, server, func(response meshPrivateResponse) bool {
		for _, node := range response.Nodes {
			if node.Identity == closedListed.identity {
				return true
			}
		}
		return false
	})
	if response.PrivateCount != 0 || len(response.PrivateNodes) != 0 {
		t.Fatalf("closed listed node was counted anonymously: %+v", response)
	}
}

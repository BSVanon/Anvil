package main

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

func TestPublicStartupStartsStandardGASPOnce(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "wallet"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = root
	cfg.Node.APIListen = "127.0.0.1:0"
	// An origin with a path exercises public startup without minting adverts.
	cfg.Node.PublicURL = "https://node.invalid/local"
	cfg.Identity.WIF = key.Wif()
	cfg.Providers.Order = []string{"whatsonchain"}
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.GASPPeers = config.GASPPeersMesh
	rt := &nodeRuntime{
		cfg: cfg, logger: newFederationTestLogger(), envStore: newGASPTestEnvelopeStore(t, root),
		syncer: &headers.Syncer{}, v3Eng: newSyncConfigTestEngine([]string{memberSyncTestTopic}, nil, nil),
	}
	t.Cleanup(rt.close)
	rt.wireWallet()
	if rt.nodeWallet == nil || rt.startGASP == nil {
		t.Fatal("wallet startup did not prepare standard GASP")
	}
	var calls []gaspDiscoveryPolicy
	rt.startGASP = func(policy gaspDiscoveryPolicy) { calls = append(calls, policy) }
	rt.wireAPI()
	if len(calls) != 1 {
		t.Fatalf("standard GASP start called %d times, want 1", len(calls))
	}
	policy := calls[0]
	if want := hex.EncodeToString(key.PubKey().Compressed()); policy.self != want || policy.scope != config.GASPPeersMesh || policy.meshIdentities == nil {
		t.Fatalf("standard GASP start got self=%q scope=%q mesh source present=%t, want self=%q with mesh scope and source",
			policy.self, policy.scope, policy.meshIdentities != nil, want)
	}
	peer, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	hb := signedGASPTestHeartbeat(peer)
	if err := rt.envStore.Ingest(&hb); err != nil {
		t.Fatal(err)
	}
	identities := policy.meshIdentities()
	if _, ok := identities[hb.Pubkey]; !ok {
		t.Fatalf("standard GASP mesh source returned %v after heartbeat, want %s", identities, hb.Pubkey)
	}
}

type gaspPolicyCapturingStorage struct {
	engine.Storage
	policies chan<- gaspDiscoveryPolicy
}

func (s gaspPolicyCapturingStorage) GetLastInteraction(ctx context.Context, _, _ string) (float64, error) {
	policy, _ := ctx.Value(gaspDiscoveryPolicyKey{}).(gaspDiscoveryPolicy)
	s.policies <- policy
	return 0, context.Canceled
}

func TestWireV3FederationMintSuppliesLocalSHIPHosts(t *testing.T) {
	db, err := leveldb.Open(storage.NewMemStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	shipStore := federation.NewSHIPStorage(db)
	identity := shipTestIdentity(t, newFederationTestWallet(t))
	if err := shipStore.StoreSHIPRecord(t.Context(), "tx", 0, identity, standardSyncPeer, memberSyncTestTopic); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.PublicURL = "https://node.invalid"
	cfg.Mesh.Unlisted = true
	cfg.Overlay.EnableGASPSync = true
	eng := newSyncConfigTestEngine([]string{memberSyncTestTopic}, nil, nil)
	policies := make(chan gaspDiscoveryPolicy, 1)
	eng.Storage = gaspPolicyCapturingStorage{policies: policies}
	stop, _, start := wireV3FederationMint(cfg, eng, nil, shipStore, nil, nil, nil, nil, newFederationTestLogger())
	t.Cleanup(stop)
	if start == nil {
		t.Fatal("federation did not prepare standard GASP")
	}
	start(gaspDiscoveryPolicy{
		scope:          config.GASPPeersMesh,
		meshIdentities: func() map[string]struct{} { return map[string]struct{}{identity: {}} },
	})
	select {
	case policy := <-policies:
		if policy.shipHosts == nil {
			t.Fatal("standard GASP started without the local SHIP host source")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("standard GASP did not select the peer from local SHIP storage")
	}
}

func TestNamedPeerStartupMakesNoPublicGASPRequests(t *testing.T) {
	var publicLookups, publicGASP, memberRequests atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lookup":
			// Count tracker traffic too, since resolving ls_ship can query a tracker first.
			publicLookups.Add(1)
		case "/requestSyncResponse", "/requestForeignGASPNode":
			publicGASP.Add(1)
		case "/member/requestSyncResponse", "/member/.well-known/auth", "/.well-known/auth":
			memberRequests.Add(1)
		}
		// The member route exists, so there is no legacy fallback to exercise.
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(peer.Close)
	cfg := &config.Config{}
	cfg.Node.PublicURL = "https://node.invalid"
	cfg.Overlay.EnableGASPSync = true
	cfg.Overlay.NamedPeers = []string{peer.URL}
	cfg.Overlay.SHIPTrackers = []string{peer.URL}
	cfg.Overlay.SLAPTrackers = []string{peer.URL}
	eng, store := newMemberSyncEngine(t, true)
	finished := &memberGASPStartupLog{Handler: newFederationTestLogger().Handler(), done: make(chan struct{})}
	stop, _, start := wireV3FederationMint(cfg, eng, nil, nil, nil, store, newFederationTestWallet(t), nil, slog.New(finished))
	t.Cleanup(stop)
	if start == nil {
		t.Fatal("named-peer startup did not prepare deferred GASP")
	}
	start(gaspDiscoveryPolicy{})
	select {
	case <-finished.done:
	case <-time.After(10 * time.Second):
		t.Fatal("initial named-peer GASP run did not finish")
	}
	if memberRequests.Load() == 0 {
		t.Fatal("named-peer startup made no member GASP attempt")
	}
	if lookups, requests := publicLookups.Load(), publicGASP.Load(); lookups != 0 || requests != 0 {
		t.Fatalf("named-peer startup made %d public lookup requests and %d public GASP requests, want zero of both", lookups, requests)
	}
}

type memberGASPStartupLog struct {
	slog.Handler
	done chan struct{}
	once sync.Once
}

func (h *memberGASPStartupLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "GASPSync loop started" {
		h.once.Do(func() { close(h.done) })
	}
	return h.Handler.Handle(ctx, record)
}

func newGASPTestEnvelopeStore(t *testing.T, root string) *envelope.Store {
	t.Helper()
	store, err := envelope.NewStore(filepath.Join(root, "envelopes"), 300, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func signedGASPTestHeartbeat(key *ec.PrivateKey) envelope.Envelope {
	hb := envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", Payload: `{"node":"peer"}`, TTL: 300, Timestamp: time.Now().Unix()}
	hb.Sign(key)
	return hb
}

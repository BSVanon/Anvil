package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

const memberSyncTestTopic = "tm_member_sync_test"

type memberSyncTestManager struct{}

func (memberSyncTestManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{OutputsToAdmit: []uint32{0}}, nil
}

func (memberSyncTestManager) IdentifyNeededInputs(context.Context, *transaction.Beef, *chainhash.Hash) ([]*transaction.Outpoint, error) {
	return nil, nil
}

func (memberSyncTestManager) GetDocumentation() string       { return "" }
func (memberSyncTestManager) GetMetaData() *overlay.MetaData { return &overlay.MetaData{} }

type syncHandlerClient struct {
	handler http.Handler
}

func (c syncHandlerClient) Do(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	recorder := httptest.NewRecorder()
	c.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

type statusSyncClient struct {
	status int
	mu     sync.Mutex
	paths  []string
}

func (c *statusSyncClient) Do(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.paths = append(c.paths, request.URL.Path)
	c.mu.Unlock()
	return &http.Response{
		StatusCode: c.status, Header: make(http.Header), Request: request,
		Body: io.NopCloser(strings.NewReader(`{"error":"fixed"}`)),
	}, nil
}

func (c *statusSyncClient) saw(path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, seen := range c.paths {
		if seen == path {
			return true
		}
	}
	return false
}

type countingSyncClient struct{ calls atomic.Int64 }

func (c *countingSyncClient) Do(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, context.Canceled
}

type emptyRecordingSyncClient struct {
	mu    sync.Mutex
	pairs map[string]struct{}
}

func (c *emptyRecordingSyncClient) Do(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	if c.pairs == nil {
		c.pairs = make(map[string]struct{})
	}
	c.pairs[request.URL.Host+"|"+request.Header.Get("X-BSV-Topic")] = struct{}{}
	c.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Request: request,
		Body: io.NopCloser(strings.NewReader(`{"UTXOList":[],"since":0}`)),
	}, nil
}

func (c *emptyRecordingSyncClient) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pairs)
}

func newMemberSyncEngine(t *testing.T, closed bool) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	root := t.TempDir()
	directory, err := anviloverlay.NewDirectory(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	store := anvilstorage.New(directory.DB())
	if err := store.InitializeProvenance(context.Background(), closed); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	overlaytest.SeedFundingBlock(t, headerStore)
	managers := map[string]engine.TopicManager{
		memberSyncTestTopic: memberSyncTestManager{},
		"tm_member_second":  memberSyncTestManager{},
		"tm_member_third":   memberSyncTestManager{},
	}
	eng := engine.NewEngine(&engine.Config{
		Storage: store, ChainTracker: headerStore, HostingURL: "https://node.invalid",
		Managers: managers,
	})
	eng.SyncConfiguration = buildSyncConfiguration(eng, []string{"http://peer.invalid"})
	return eng, store
}

func memberSyncTaggedBEEF(t *testing.T) (overlay.TaggedBEEF, *transaction.Outpoint) {
	t.Helper()
	tx := overlaytest.FundingTx()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return overlay.TaggedBEEF{Beef: blob, Topics: []string{memberSyncTestTopic}}, &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
}

func TestNamedPeer404FallsBackAndStoresReceivedOutputAsMember(t *testing.T) {
	source, _ := newMemberSyncEngine(t, true)
	tagged, outpoint := memberSyncTaggedBEEF(t)
	if _, err := source.Submit(provenance.WithIngress(context.Background(), provenance.IngressMember), tagged, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatalf("source submit: %v", err)
	}

	handlers := v3engine.NewHandlers(source)
	legacyMux := http.NewServeMux()
	legacyMux.HandleFunc("/requestSyncResponse", handlers.MemberRequestSyncResponse)
	legacyMux.HandleFunc("/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	auth404 := &statusSyncClient{status: http.StatusNotFound}
	target, targetStore := newMemberSyncEngine(t, true)
	peer := "http://legacy.invalid/"
	if err := syncNamedPeer(context.Background(), target, memberSyncTestTopic, peer, 1, auth404, syncHandlerClient{handler: legacyMux}, slog.Default(), nil); err != nil {
		t.Fatalf("fallback sync: %v", err)
	}
	if !auth404.saw("/member/requestSyncResponse") {
		t.Fatal("member route was not checked before fallback, or trailing slash was not normalized")
	}
	topic := memberSyncTestTopic
	if _, err := targetStore.FindOutput(context.Background(), outpoint, &topic, nil, false); err != nil {
		t.Fatalf("received output missing: %v", err)
	}
	public := provenance.WithRequester(context.Background(), provenance.RequesterPublic)
	if _, err := targetStore.FindOutput(public, outpoint, &topic, nil, false); err != engine.ErrNotFound {
		t.Fatalf("received output public read = %v, want not found", err)
	}
}

func TestNamedPeerAuthRefusalsNeverFallBack(t *testing.T) {
	for _, test := range []struct {
		status int
		code   string
	}{{http.StatusUnauthorized, memberGASPUnauthorizedCode}, {http.StatusForbidden, memberGASPForbiddenCode}} {
		t.Run(test.code, func(t *testing.T) {
			eng, _ := newMemberSyncEngine(t, true)
			auth := &statusSyncClient{status: test.status}
			plain := &countingSyncClient{}
			tracker := gaspstatus.New(60)
			err := syncNamedPeer(context.Background(), eng, memberSyncTestTopic, "http://peer.invalid", 1, auth, plain, slog.Default(), tracker)
			if err == nil || err.Error() != test.code {
				t.Fatalf("error = %v, want %s", err, test.code)
			}
			if plain.calls.Load() != 0 {
				t.Fatalf("canonical fallback calls = %d, want 0", plain.calls.Load())
			}
			warning := tracker.PeerRefusalWarning()
			if !strings.Contains(warning, "http://peer.invalid") || !strings.Contains(warning, test.code) {
				t.Fatalf("health warning = %q", warning)
			}
		})
	}
}

func TestNamedPeerLoopOwnsEveryTopicWithoutEngineDoubleSync(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	for topic, cfg := range eng.SyncConfiguration {
		if cfg.Type != engine.SyncConfigurationPeers || len(cfg.Peers) != 0 {
			t.Fatalf("engine config %s = %+v, want peerless peers config", topic, cfg)
		}
	}
	if err := eng.StartGASPSync(context.Background()); err != nil {
		t.Fatalf("peerless engine sync: %v", err)
	}
	memberClient := &emptyRecordingSyncClient{}
	canonicalClient := &countingSyncClient{}
	peers := []string{"http://a.invalid/", "http://b.invalid"}
	if err := syncNamedPeersOnce(context.Background(), eng, peers, memberClient, canonicalClient, slog.Default(), nil, nil); err != nil {
		t.Fatalf("Anvil member sync: %v", err)
	}
	want := len(eng.ListTopicManagers()) * len(peers)
	if memberClient.count() != want {
		t.Fatalf("member topic/peer pairs = %d, want %d", memberClient.count(), want)
	}
	if canonicalClient.calls.Load() != 0 {
		t.Fatalf("canonical fallback calls = %d, want 0", canonicalClient.calls.Load())
	}
}

func TestMemberGASPHealthWarningsSurfaceOnStatusForDoctor(t *testing.T) {
	tracker := gaspstatus.New(60)
	tracker.RecordPeerRefusal("https://peer.invalid", memberGASPForbiddenCode)
	for _, test := range []struct {
		name       string
		allowed    []string
		wantPublic string
		wantDoctor string
	}{
		{"empty allowlist", nil, "", "named peers cannot receive protected outputs"},
		{"peer refusal", []string{"02" + strings.Repeat("11", 32)}, "", "https://peer.invalid (" + memberGASPForbiddenCode + ")"},
	} {
		t.Run(test.name, func(t *testing.T) {
			headerStore, err := headers.NewTestStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = headerStore.Close() })
			srv := api.NewServer(api.ServerConfig{NodeName: "test", HeaderStore: headerStore, AuthToken: "token"})
			t.Cleanup(srv.Close)
			srv.RegisterOperatorHealthCheck("overlay_member_sync", func() string {
				return memberGASPHealthWarning([]string{"https://peer.invalid"}, test.allowed, nil)
			})
			srv.RegisterOperatorHealthCheck("overlay_member_peer", tracker.PeerRefusalWarning)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
			var body struct {
				Warnings []string `json:"warnings"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			publicWarnings := strings.Join(body.Warnings, "\n")
			if strings.Contains(publicWarnings, "peer.invalid") {
				t.Fatalf("public status exposed peer URL: %q", publicWarnings)
			}
			if strings.Contains(publicWarnings, "named peers cannot receive protected outputs") {
				t.Fatalf("public status exposed membership configuration: %q", publicWarnings)
			}
			if test.wantPublic != "" && !strings.Contains(publicWarnings, test.wantPublic) {
				t.Fatalf("status warnings = %q, want %q", body.Warnings, test.wantPublic)
			}
			if test.wantDoctor == "" {
				return
			}
			adminRequest := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
			adminRequest.Header.Set("Authorization", "Bearer token")
			adminResponse := httptest.NewRecorder()
			srv.Handler().ServeHTTP(adminResponse, adminRequest)
			var doctor map[string]interface{}
			if err := json.Unmarshal(adminResponse.Body.Bytes(), &doctor); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(memberSyncDoctorWarnings(doctor), "\n"); !strings.Contains(got, test.wantDoctor) {
				t.Fatalf("doctor warnings = %q, want %q", got, test.wantDoctor)
			}
		})
	}
}

var _ util.HTTPClient = syncHandlerClient{}

// The named-peer path has the same storage: its canonical fallback and its
// member route both ask the peer for an input this node lacks.
func TestNamedPeerGASPRequestsAnInputItDoesNotHold(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, true)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressMember)
	handlers := v3engine.NewHandlers(source)
	peer := "http://member.invalid"

	t.Run("canonical fallback", func(t *testing.T) {
		legacy := http.NewServeMux()
		legacy.HandleFunc("/requestSyncResponse", handlers.MemberRequestSyncResponse)
		legacy.HandleFunc("/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
		target, targetStore := newMemberSyncEngine(t, true)
		auth404 := &statusSyncClient{status: http.StatusNotFound}
		if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, auth404, syncHandlerClient{handler: legacy}, slog.Default(), nil); err != nil {
			t.Fatalf("fallback sync: %v", err)
		}
		if !held(t, targetStore, spend) {
			t.Fatal("the served output was not admitted")
		}
		cursor, err := targetStore.GetLastInteraction(t.Context(), peer+"#anvil-public-fallback", memberSyncTestTopic)
		if err != nil || cursor <= 0 {
			t.Fatalf("fallback cursor = %v (err %v), want it past the served output", cursor, err)
		}
	})

	t.Run("member route", func(t *testing.T) {
		member := http.NewServeMux()
		member.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
		member.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
		target, targetStore := newMemberSyncEngine(t, true)
		client := &gaspPeerClient{handler: member}
		if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), nil); err != nil {
			t.Fatalf("member sync: %v", err)
		}
		if !held(t, targetStore, spend) {
			t.Fatal("the served output was not admitted")
		}
		if graphs, _ := client.take(); graphs[spend.String()] < 2 {
			t.Fatalf("node requests by graph = %v, want the output and its missing input", graphs)
		}
		score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
		if err != nil || score <= 0 || after == nil {
			t.Fatalf("member cursor = %v/%v (err %v), want it past the served output", score, after, err)
		}
	})
}

func TestStandardGASPSyncsLocalMeshSHIPHost(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newMemberSyncEngine(t, false)
	target.SyncConfiguration = map[string]engine.SyncConfiguration{memberSyncTestTopic: {Type: engine.SyncConfigurationSHIP, Concurrency: 1}}
	identity := shipTestIdentity(t, newFederationTestWallet(t))
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
		scope:          config.GASPPeersMesh,
		meshIdentities: func() map[string]struct{} { return map[string]struct{}{identity: {}} },
		shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) {
			return []federation.SHIPHost{{IdentityKey: identity, Domain: standardSyncPeer}}, nil
		},
	})
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	if err := syncStandardPeersOnce(ctx, target, client, slog.Default(), nil, newGASPSyncBackoff(60, 60)); err != nil {
		t.Fatal(err)
	}
	if !held(t, targetStore, spend) {
		t.Fatal("the output served by the mesh peer was not admitted")
	}
}

func TestStandardGASPNamedPeersMakesNoSHIPQuery(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	resolver := &countingErrResolver{err: errors.New("unexpected public lookup")}
	eng.LookupResolver = resolver
	client := &statusSyncClient{status: http.StatusNoContent}
	if err := syncStandardPeersOnce(t.Context(), eng, client, newFederationTestLogger(), nil, newGASPSyncBackoff(1, 1)); err != nil {
		t.Fatal(err)
	}
	if resolver.queries != 0 || len(client.paths) != 0 {
		t.Fatalf("queries = %d, GASP paths = %v, want neither", resolver.queries, client.paths)
	}
}

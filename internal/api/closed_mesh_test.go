package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BurntSushi/toml"
)

func TestAdminSettingsMeshClosedBoolean(t *testing.T) {
	store, path, _ := newAdminSettingsStore(t, nil, "", "")
	manager := gossip.NewManager(gossip.ManagerConfig{})
	t.Cleanup(manager.Stop)
	srv := NewServer(ServerConfig{AuthToken: "token", GossipMgr: manager, Admin: AdminConfig{Settings: store}})
	assertSetting := func(want bool, source settings.Source) {
		t.Helper()
		response := tokenAdminRequest(srv, http.MethodGet, "/admin/settings", "token", "")
		var entries []settings.Entry
		if response.Code != http.StatusOK {
			t.Fatalf("GET settings = %d %s", response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), &entries); err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Key == "mesh.closed" {
				if entry.Value != want || entry.Source != source || entry.Applies != settings.AppliesRestart {
					t.Fatalf("mesh.closed entry = %+v, want %v from %s on restart", entry, want, source)
				}
				return
			}
		}
		t.Fatal("GET settings omitted mesh.closed")
	}
	assertSetting(false, settings.SourceDefault)
	patched := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"mesh.closed":true}}`)
	if patched.Code != http.StatusOK || !strings.Contains(patched.Body.String(), `"applies":"restart"`) {
		t.Fatalf("PATCH settings = %d %s", patched.Code, patched.Body.String())
	}
	assertSetting(true, settings.SourceOverlay)
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/node", "token", "")
	var node struct{ Features []FeatureLine }
	if response.Code != http.StatusOK {
		t.Fatalf("GET node = %d %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &node); err != nil {
		t.Fatal(err)
	}
	line := featureByName(node.Features)["closed_mesh"]
	if line.On || !line.PendingRestart || line.Key != "mesh.allowed_peers" || line.Source != FeatureSourceDefault ||
		!strings.Contains(line.Summary, "pending restart: mesh.closed from overlay") {
		t.Fatalf("running open node's feature = %+v", line)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	restarted := gossip.NewManager(gossip.ManagerConfig{Closed: cfg.Mesh.Closed, AllowedPeers: cfg.Mesh.AllowedPeers})
	t.Cleanup(restarted.Stop)
	srv = NewServer(ServerConfig{AuthToken: "token", GossipMgr: restarted, Admin: AdminConfig{Settings: store, MeshClosureSource: cfg.Mesh.ClosureSource()}})
	if line := featureByName(srv.features())["closed_mesh"]; !line.On || line.PendingRestart || line.Key != "mesh.closed" || line.Source != FeatureSourceOverride {
		t.Fatalf("restarted closed node's feature = %+v", line)
	}
}

func TestClosedMeshFeatureKeepsStartupAttribution(t *testing.T) {
	const member = "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"
	store, path, _ := newAdminSettingsStore(t, nil, "", "[mesh]\nallowed_peers = [\""+member+"\"]\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	manager := gossip.NewManager(gossip.ManagerConfig{Closed: cfg.Mesh.Closed, AllowedPeers: cfg.Mesh.AllowedPeers})
	t.Cleanup(manager.Stop)
	srv := NewServer(ServerConfig{AuthToken: "token", GossipMgr: manager, Admin: AdminConfig{Settings: store, MeshClosureSource: cfg.Mesh.ClosureSource()}})
	assertFeature := func(pending string) {
		t.Helper()
		response := tokenAdminRequest(srv, http.MethodGet, "/admin/node", "token", "")
		var node struct{ Features []FeatureLine }
		if response.Code != http.StatusOK {
			t.Fatalf("GET node = %d %s", response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), &node); err != nil {
			t.Fatal(err)
		}
		line := featureByName(node.Features)["closed_mesh"]
		if !line.On || line.Key != "mesh.allowed_peers" || line.Source != FeatureSourceConfig ||
			line.PendingRestart != (pending != "") || !strings.Contains(line.Summary, pending) {
			t.Fatalf("closed mesh feature = %+v, pending summary must contain %q", line, pending)
		}
	}
	assertFeature("")
	if response := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"mesh.allowed_peers":["`+member+`"]}}`); response.Code != http.StatusOK {
		t.Fatalf("PATCH settings = %d %s", response.Code, response.Body.String())
	}
	assertFeature("pending restart: mesh.allowed_peers from overlay")
	if _, err := store.Unset("mesh.allowed_peers", settings.OverlayLayer); err != nil {
		t.Fatal(err)
	}
	if response := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"mesh.closed":true}}`); response.Code != http.StatusOK {
		t.Fatalf("PATCH settings = %d %s", response.Code, response.Body.String())
	}
	assertFeature("pending restart: mesh.closed from overlay")
}

func TestAdminPeersFirstAndLastOnClosedGateway(t *testing.T) {
	const member = "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"
	const peerURL = "https://peer.example"
	store, path, _ := newAdminSettingsStore(t, nil, "", `[mesh]
closed = true
seeds = []
allowed_peers = []
[overlay]
named_peers = []
[bsv]
header_fallback_peers = []
`)
	cfg, err := config.Load(path)
	if err != nil || len(cfg.BSV.HeaderFallbackPeers) == 0 {
		t.Fatalf("expected a synthesized runtime header fallback, config error = %v", err)
	}
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store, Mode: "gateway"}})
	assertLists := func(method, route, body string, want int) {
		t.Helper()
		response := tokenAdminRequest(srv, method, route, "token", body)
		if response.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", method, route, response.Code, response.Body.String())
		}
		var peers adminPeersResponse
		if err := json.Unmarshal(response.Body.Bytes(), &peers); err != nil {
			t.Fatal(err)
		}
		if len(peers.AllowedPeers) != want || len(peers.Seeds) != want || len(peers.NamedPeers) != want || len(peers.HeaderFallbackPeers) != want {
			t.Fatalf("want four lists of length %d, got %+v", want, peers)
		}
		if want > 0 && peers.HeaderFallbackPeers[0] != peerURL {
			t.Fatalf("configured header peers = %v", peers.HeaderFallbackPeers)
		}
	}
	assertLists(http.MethodGet, "/admin/peers", "", 0)
	assertLists(http.MethodPost, "/admin/peers", `{"pubkey":"`+member+`","mesh_url":"wss://peer.example/mesh","overlay_url":"`+peerURL+`"}`, 1)
	assertLists(http.MethodGet, "/admin/peers", "", 1)
	assertLists(http.MethodDelete, "/admin/peers/"+member, "", 0)
	assertLists(http.MethodGet, "/admin/peers", "", 0)
	closed, err := store.Get("mesh.closed")
	if err != nil || closed.Value != true || closed.Source != settings.SourceBase {
		t.Fatalf("mesh.closed changed: %+v, err %v", closed, err)
	}
}

func TestAdminDoctorClosedMeshWithoutMembers(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Doctor: doctor.Inputs{
		Configured: true, GatewayEnabled: true, MeshClosed: true,
	}}})
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if response.Code != http.StatusOK {
		t.Fatalf("GET doctor = %d %s", response.Code, response.Body.String())
	}
	var report doctor.Report
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	assertDoctorStatus(t, report.Results, "gateway.allowed_peers", doctor.StatusOK)
	if !strings.Contains(response.Body.String(), "closed mesh, no member peers yet") {
		t.Fatal("doctor omitted the closed mesh pass summary")
	}
}

func TestAdminPeerRemovalPreservesClosedMesh(t *testing.T) {
	const member = "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"
	store, path, dataDir := newAdminSettingsStore(t, nil, "", `[mesh]
closed = true
seeds = ["wss://peer.example/mesh"]
allowed_peers = ["`+member+`"]
[overlay]
named_peers = ["https://peer.example"]
[bsv]
header_fallback_peers = ["https://peer.example"]
`)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store, Mode: "gateway"}})
	removed := tokenAdminRequest(srv, http.MethodDelete, "/admin/peers/"+member, "token", "")
	if removed.Code != http.StatusOK {
		t.Fatalf("DELETE peer = %d %s", removed.Code, removed.Body.String())
	}
	var written config.Config
	metadata, err := toml.DecodeFile(filepath.Join(dataDir, settings.OverlayFileName), &written)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range adminPeerKeys {
		if !metadata.IsDefined(strings.Split(key, ".")...) {
			t.Fatalf("peer overlay omitted %s", key)
		}
	}
	if len(written.Mesh.AllowedPeers)+len(written.Mesh.Seeds)+len(written.Overlay.NamedPeers)+len(written.BSV.HeaderFallbackPeers) != 0 {
		t.Fatalf("peer overlay contains peer entries: members=%v, seeds=%v, named=%v, header=%v",
			written.Mesh.AllowedPeers, written.Mesh.Seeds, written.Overlay.NamedPeers, written.BSV.HeaderFallbackPeers)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !gossip.ConfiguredMeshClosed(cfg.Mesh.Closed, cfg.Mesh.AllowedPeers) || len(cfg.Mesh.AllowedPeers) != 0 {
		t.Fatalf("reloaded mesh has closed=%v and members=%v", cfg.Mesh.Closed, cfg.Mesh.AllowedPeers)
	}
}

func TestClosedMeshSettingStaysOffPublicRoutes(t *testing.T) {
	manager := gossip.NewManager(gossip.ManagerConfig{Closed: true})
	t.Cleanup(manager.Stop)
	store, _, _ := newAdminSettingsStore(t, nil, "", "[mesh]\nclosed = true\n")
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.GossipMgr = manager
		cfg.Admin.Settings = store
	})
	for _, path := range []string{"/status", "/mesh/status", "/mesh/nodes", "/.well-known/anvil", "/mesh/unknown"} {
		response := httptest.NewRecorder()
		srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		want := http.StatusOK
		if path == "/mesh/unknown" {
			want = http.StatusNotFound
		}
		if response.Code != want {
			t.Fatalf("GET %s = %d %s", path, response.Code, response.Body.String())
		}
		for _, private := range []string{`"closed"`, "mesh.closed", "closed_mesh", "allowed_peers", "peer_list"} {
			if strings.Contains(response.Body.String(), private) {
				t.Errorf("GET %s exposed %q: %s", path, private, response.Body.String())
			}
		}
	}
}

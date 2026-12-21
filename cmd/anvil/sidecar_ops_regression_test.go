package main

import (
	"context"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestClosedHeartbeatRelayPushCatchUpAndPublicView(t *testing.T) {
	const topic = "mesh:heartbeat"
	newKey := func() *ec.PrivateKey {
		key, err := ec.NewPrivateKey()
		require.NoError(t, err)
		return key
	}
	id := func(key *ec.PrivateKey) string { return hex.EncodeToString(key.PubKey().Compressed()) }
	aKey, bKey, cKey, catchKey := newKey(), newKey(), newKey(), newKey()
	newPeer := func(key *ec.PrivateKey, cfg gossip.ManagerConfig) (*gossip.Manager, *envelope.Store, <-chan *envelope.Envelope) {
		store := newGASPTestEnvelopeStore(t, t.TempDir())
		wallet, err := sdkwallet.NewCompletedProtoWallet(key)
		require.NoError(t, err)
		cfg.Wallet, cfg.Store, cfg.IdentityKey = wallet, store, key
		cfg.Logger = newFederationTestLogger()
		cfg.LocalInterests = []string{topic}
		received := make(chan *envelope.Envelope, 4)
		cfg.OnEnvelope = func(env *envelope.Envelope) { received <- env }
		mgr := gossip.NewManager(cfg)
		t.Cleanup(mgr.Stop)
		return mgr, store, received
	}
	a, aStore, _ := newPeer(aKey, gossip.ManagerConfig{AllowedPeers: []string{id(bKey)}})
	b, bStore, bReceived := newPeer(bKey, gossip.ManagerConfig{Classes: []gossip.PeerClass{{
		Name: "feed", Peers: []string{id(cKey), id(catchKey)}, Exposure: "public", SendTopics: []string{topic},
		ReceiveTopics: []string{topic}, RatePerSec: 50, RateBurst: 100,
	}}})
	c, _, cReceived := newPeer(cKey, gossip.ManagerConfig{})
	bServer := httptest.NewServer(b.MeshHandler())
	t.Cleanup(bServer.Close)
	aServer := httptest.NewServer(a.MeshHandler())
	t.Cleanup(aServer.Close)
	connect := func(manager *gossip.Manager, server *httptest.Server) {
		require.NoError(t, manager.ConnectPeer(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")))
	}
	connect(b, aServer)
	connect(c, bServer)
	require.Eventually(t, func() bool { return len(a.Interests()) != 0 && len(b.Interests()) >= 2 }, 5*time.Second, 10*time.Millisecond)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	t.Cleanup(upstream.Close)
	reg := sidecar.New(t.TempDir(), nil)
	require.NoError(t, reg.Add(sidecar.DefaultEntry("restricted", upstream.URL)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); reg.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return len(reg.Advertisements(true)) == 1 }, time.Second, 10*time.Millisecond)
	require.Len(t, heartbeatServicesFn(reg, b)(), 1)
	unlisted := gossip.NewManager(gossip.ManagerConfig{Unlisted: true})
	require.Empty(t, heartbeatServicesFn(reg, unlisted)())
	pub := feeds.NewPublisher(aKey, aStore, a.BroadcastHeartbeat, "restricted-node", "v3.10", newFederationTestLogger())
	go pub.RunHeartbeat(ctx, time.Minute, feeds.HeartbeatSources{
		HeightFn: func() uint32 { return 5 }, PeersFn: func() int { return 1 },
		TopicsFn: func() map[string]int { return nil }, ServicesFn: heartbeatServicesFn(reg, a),
	})
	check := func(received <-chan *envelope.Envelope) {
		t.Helper()
		select {
		case env := <-received:
			require.Equal(t, id(aKey), env.Pubkey)
			require.NotContains(t, env.Payload, `"services"`)
		case <-time.After(5 * time.Second):
			t.Fatal("base heartbeat did not arrive")
		}
	}
	check(bReceived)
	check(cReceived)
	catch, catchStore, _ := newPeer(catchKey, gossip.ManagerConfig{})
	connect(catch, bServer)
	require.Eventually(t, func() bool {
		hbs, err := catchStore.QueryExactTopic(topic, 1)
		return err == nil && len(hbs) == 1 && hbs[0].Pubkey == id(aKey) && !hbs[0].HeartbeatHasServices()
	}, 5*time.Second, 10*time.Millisecond)

	hs, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = hs.Close() })
	srv := api.NewServer(api.ServerConfig{HeaderStore: hs, EnvelopeStore: bStore, PublicationPolicy: gossip.NewPublicationPolicy(gossip.PublicationPolicyConfig{Manager: b}), IdentityPub: id(bKey)})
	t.Cleanup(srv.Close)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mesh/nodes?include=services", nil))
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), id(aKey))
	require.NotContains(t, w.Body.String(), "/svc/")
}

func TestHeartbeatDemandIgnoresMalformedServiceExtension(t *testing.T) {
	store := newGASPTestEnvelopeStore(t, t.TempDir())
	manager := gossip.NewManager(gossip.ManagerConfig{})
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	for _, payload := range []string{
		`{"demand":{"sample":5},"services":{"invalid":true}}`,
		`{"demand":{"partial":6},"services":{"invalid":true},"height":"invalid"}`,
	} {
		env := &envelope.Envelope{Type: "data", Topic: "mesh:heartbeat", TTL: 300, Timestamp: time.Now().Unix(), Payload: payload}
		env.Sign(key)
		require.NoError(t, store.Ingest(env))
		mergePublicHeartbeatDemand(store, manager, env)
	}
	require.Equal(t, 5, manager.TopicDemand("sample"))
	require.Equal(t, 6, manager.TopicDemand("partial"), "demand must survive errors decoding unrelated heartbeat fields")
}

func TestMeshStartupHeartbeatPublishesSidecarServices(t *testing.T) {
	data := t.TempDir()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	t.Cleanup(upstream.Close)
	registry := sidecar.New(data, nil)
	require.NoError(t, registry.Add(sidecar.DefaultEntry("worker", upstream.URL)))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); registry.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return registry.Healthy("worker") }, time.Second, 10*time.Millisecond)

	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	cfg := &config.Config{Node: config.NodeConfig{DataDir: data, Listen: "127.0.0.1:0"}}
	cfg.Identity.WIF = key.Wif()
	headerStore, err := headers.NewTestStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = headerStore.Close() })
	logger := newFederationTestLogger()
	store := newGASPTestEnvelopeStore(t, data)
	rt := &nodeRuntime{cfg: cfg, logger: logger, nodeWallet: newPaymentTestNodeWallet(t), sidecars: registry,
		envStore: store, headerStore: headerStore, broadcaster: txrelay.NewBroadcaster(nil, nil, logger),
		identityPrivKey: key, identityPubHex: hex.EncodeToString(key.PubKey().Compressed())}
	t.Cleanup(rt.close)
	rt.wireMesh()
	require.NotNil(t, rt.startMesh)
	rt.startMesh()
	var heartbeat *envelope.Envelope
	require.Eventually(t, func() bool {
		rows, err := store.QueryExactTopic("mesh:heartbeat", 1)
		if err != nil || len(rows) != 1 {
			return false
		}
		heartbeat = rows[0]
		return true
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, rt.identityPubHex, heartbeat.Pubkey)
	ads := heartbeat.HeartbeatAdvertisements()
	require.Len(t, ads, 1)
	require.Equal(t, "/svc/worker/", ads[0].Path)
}

func TestMeshListenerWinsSidecarControlCollisionAtStartup(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	data := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(data, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	e := sidecar.DefaultEntry("observer", "http://127.0.0.1:1")
	e.Events = []string{"envelope.stored"}
	require.NoError(t, sidecar.New(data, nil).Add(e))
	cfg := &config.Config{Node: config.NodeConfig{DataDir: data, APIListen: "127.0.0.1:0", Listen: addr}}
	rt := &nodeRuntime{cfg: cfg, logger: newFederationTestLogger(), nodeWallet: newPaymentTestNodeWallet(t),
		envStore: newGASPTestEnvelopeStore(t, data), spends: &spendVerification{}}
	t.Cleanup(rt.close)
	rt.wireMesh()
	rt.wireAPI()
	client := loopbackHTTP(time.Second)
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://" + addr + "/mesh")
	require.NoError(t, err)
	defer resp.Body.Close()
	// A plain HTTP request reaches the WebSocket handler. The competing
	// control listener would reject this path with 404.
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestSidecarCLIAndDoctorUseConfiguredTransport(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		address := "127.0.0.1:0"
		if !useTLS {
			address = "[::1]:0"
		}
		t.Run(address, func(t *testing.T) {
			dir := t.TempDir()
			reg := sidecar.New(dir, nil)
			srv := api.NewServer(api.ServerConfig{AuthToken: "operator-token"})
			t.Cleanup(srv.Close)
			srv.SetSidecars(reg)
			listener, err := net.Listen("tcp", address)
			require.NoError(t, err)
			server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: srv.Handler()}}
			var tlsConfig string
			if useTLS {
				server.StartTLS()
				cert := filepath.Join(dir, "server.pem")
				require.NoError(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
				tlsConfig = fmt.Sprintf("tls_cert = %q\ntls_key = %q\n", cert, "unused-by-client.pem")
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
			t.Cleanup(upstream.Close)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); reg.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			conf := filepath.Join(dir, "anvil.toml")
			require.NoError(t, os.WriteFile(conf, []byte(fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = \"operator-token\"\n%s",
				dir, listener.Addr().String(), tlsConfig)), 0600))
			file := filepath.Join(dir, "entry.json")
			body := fmt.Sprintf(`{"name":"worker","upstream":%q}`, upstream.URL) + strings.Repeat(" ", 128<<10)
			require.NoError(t, os.WriteFile(file, []byte(body), 0600))
			run := func(args ...string) map[string]any {
				t.Helper()
				out, _, err := runSidecar(append(args, "--config", conf))
				require.NoError(t, err)
				return out
			}
			require.Equal(t, "worker", run("add", file)["name"])
			require.Equal(t, "worker", run("set", "worker", file)["name"])
			require.Len(t, run("list")["sidecars"], 1)
			require.Eventually(t, func() bool { return reg.Healthy("worker") }, time.Second, 10*time.Millisecond)
			cfg, err := loadConfigCLI(conf)
			require.NoError(t, err)
			rows := cliSidecarDiagnostics(cfg)
			require.Len(t, rows, 1)
			require.Equal(t, "healthy", rows[0].Health)
			if useTLS {
				// Pin another valid leaf while keeping the server and credentials identical.
				_, certificate := pem.Decode(generateDoctorTestCertBlob(t, "mismatched.invalid"))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "server.pem"), certificate, 0600))
				_, _, err := runSidecar([]string{"list", "--config", conf})
				require.EqualError(t, err, "the node did not answer; is it running?")
				offline := cliSidecarDiagnostics(cfg)
				require.Len(t, offline, 1)
				require.Equal(t, "unreachable", offline[0].Health)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "server.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
			}
			require.Equal(t, "worker", run("remove", "worker")["name"])
		})
	}
}

func TestOfflineSidecarDoctorOmitsRejectedBindingsInAllModes(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "anvil.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\n", dir)), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json"),
		[]byte(`[{"name":"worker","upstream":"http://127.0.0.1:1","lookup_services":["ls_/private/rejected"]}]`), 0600))
	cfg, err := loadConfigCLI(configPath)
	require.NoError(t, err)
	text := captureStdout(t, func() { printSidecarDoctor(cfg) })
	require.Contains(t, text, "sidecar.worker")
	require.NotContains(t, text, "/private/rejected")
	for _, mode := range []string{"--json", "--report-json"} {
		out := captureStdout(t, func() { cmdDoctor([]string{"--config", configPath, mode}) })
		require.Contains(t, out, "worker")
		require.NotContains(t, out, "/private/rejected")
	}
}

func TestDeploySidecarRegistryPreflightAndInstall(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "effective")
	require.NoError(t, os.Mkdir(data, 0700))
	file := filepath.Join(root, "sidecars-input.json")
	plans := []deployPlan{{node: "a", dataDir: data}}
	dest := filepath.Join(data, "sidecars.json")
	for _, invalid := range []string{
		`[{"name":"worker","upstream":"http://192.0.2.1:99"}]`,
		`[{"name":"worker","upstream":"http://127.0.0.1:1","admission_topics":["tm_missing"]}]`,
	} {
		require.NoError(t, os.WriteFile(file, []byte(invalid), 0600))
		require.Error(t, prepareDeploySidecars(file, plans, root))
		require.NoFileExists(t, dest)
	}
	require.NoError(t, os.WriteFile(file, []byte(`[{"name":"worker","upstream":"http://127.0.0.1:1"}]`), 0600))
	require.NoError(t, prepareDeploySidecars(file, plans, root))
	ownership := stubDeployOwnership(t, nil)
	require.NoError(t, installDeploySidecars(plans[0], false))
	require.Len(t, *ownership, 1)
	require.Contains(t, (*ownership)[0], "anvil "+filepath.Join(data, "sidecars-install-"))
	info, err := os.Stat(dest)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	reg := sidecar.New(data, nil)
	require.NoError(t, reg.Load())
	require.Len(t, reg.List(), 1)
}

func TestDeploySidecarRegistryRetryAfterLink(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	require.NoError(t, os.Mkdir(first, 0700))
	require.NoError(t, os.Mkdir(second, 0700))
	source := filepath.Join(root, "source.json")
	require.NoError(t, os.WriteFile(source, []byte(`[{"name":"worker","upstream":"http://127.0.0.1:1"}]`), 0600))
	plans := []deployPlan{{node: "a", dataDir: first}, {node: "b", dataDir: second}}
	require.NoError(t, prepareDeploySidecars(source, plans, root))
	ownership := stubDeployOwnership(t, nil)
	require.NoError(t, installDeploySidecars(plans[0], false))
	firstPath, secondPath := filepath.Join(first, "sidecars.json"), filepath.Join(second, "sidecars.json")
	linked, err := os.ReadFile(firstPath)
	require.NoError(t, err)
	// A different registry appears for the second node after preflight. Deploy
	// fails here, after publishing the first node's registry and before config.
	other := []byte("[]\n")
	require.NoError(t, os.WriteFile(secondPath, other, 0600))
	require.Error(t, installDeploySidecars(plans[1], false))
	require.Error(t, prepareDeploySidecars(source, plans, root))
	unchanged, err := os.ReadFile(secondPath)
	require.NoError(t, err)
	require.Equal(t, other, unchanged)
	require.NoError(t, os.Remove(secondPath))

	retry := []deployPlan{{node: "a", dataDir: first}, {node: "b", dataDir: second}}
	require.NoError(t, prepareDeploySidecars(source, retry, root))
	for _, plan := range retry {
		require.NoError(t, installDeploySidecars(plan, false))
	}
	unchanged, err = os.ReadFile(firstPath)
	require.NoError(t, err)
	require.Equal(t, linked, unchanged)
	require.Len(t, *ownership, 2)
	require.FileExists(t, secondPath)
	// Even a formatting change makes the mounted file a different snapshot.
	require.NoError(t, os.WriteFile(firstPath, append(linked, '\n'), 0600))
	require.Error(t, prepareDeploySidecars(source, retry, root))
}

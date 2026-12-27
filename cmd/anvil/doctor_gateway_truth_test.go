package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestGatewayDoctorCLIUsesOperatorReport(t *testing.T) {
	peerKey, err := ec.NewPrivateKey()
	require.NoError(t, err)
	localKey, err := ec.NewPrivateKey()
	require.NoError(t, err)

	peer := gossip.NewManager(gossip.ManagerConfig{Wallet: wallet.NewTestWallet(t, peerKey), IdentityKey: peerKey})
	t.Cleanup(peer.Stop)
	mesh := httptest.NewServer(peer.MeshHandler())
	t.Cleanup(mesh.Close)

	local := gossip.NewManager(gossip.ManagerConfig{
		Wallet: wallet.NewTestWallet(t, localKey), IdentityKey: localKey,
		Closed: true, AllowedPeers: []string{hex.EncodeToString(peerKey.PubKey().Compressed())},
	})
	t.Cleanup(local.Stop)
	require.NoError(t, local.ConnectPeer(t.Context(), "ws"+strings.TrimPrefix(mesh.URL, "http")))
	require.Zero(t, local.PublicPeerView().Count)

	headerStore, err := headers.NewStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = headerStore.Close() })
	srv := api.NewServer(api.ServerConfig{
		HeaderStore: headerStore,
		AuthToken:   "test-token", GossipMgr: local, EnvelopeStore: newGASPTestEnvelopeStore(t, t.TempDir()),
		Admin: api.AdminConfig{
			Doctor: doctor.Inputs{Configured: true, MeshClosed: true},
			DoctorRefresh: func() []doctor.Result {
				return []doctor.Result{
					{ID: "x402.discovery", Status: doctor.StatusOK, Fields: map[string]any{"enabled": true, "present": true}},
					{ID: "payment_paths.discovery", Status: doctor.StatusOK, Fields: map[string]any{"present": true}},
					{ID: "payment_paths.arc_enabled", Status: doctor.StatusOK, Fields: map[string]any{"enabled": true}},
				}
			},
		},
	})
	t.Cleanup(srv.Close)
	httpAPI := httptest.NewServer(srv.Handler())
	t.Cleanup(httpAPI.Close)
	root := t.TempDir()
	cfgFile := filepath.Join(root, "node.toml")
	raw := fmt.Sprintf(`
[node]
data_dir = %q
api_listen = %q
[api]
auth_token = "test-token"
payment_satoshis = 0
[bsv]
nodes = []
[mesh]
closed = true
seeds = [%q]
[overlay]
named_peers = [%q]
`, root, strings.TrimPrefix(httpAPI.URL, "http://"), "ws"+strings.TrimPrefix(mesh.URL, "http"), httpAPI.URL)
	require.NoError(t, os.WriteFile(cfgFile, []byte(raw), 0600))
	cfg, err := config.Load(cfgFile)
	require.NoError(t, err)
	live := doctorReportRegisteredHealth(cfg, baseDoctorInputs(cfg))
	found := false
	for _, result := range live {
		if result.ID == "mesh.live_peers" {
			found = true
			require.Equal(t, doctor.StatusOK, result.Status)
			require.EqualValues(t, 1, result.Fields["count"])
		}
	}
	if !found {
		t.Error("structured CLI report omitted the live operator peer count")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	proc := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayDoctorCLIProcess$")
	proc.Env = append(os.Environ(), "ANVIL_TEST_GATEWAY_DOCTOR_CONFIG="+cfgFile, "ANVIL_IDENTITY_WIF="+localKey.Wif())
	out, err := proc.CombinedOutput()
	var exit *exec.ExitError
	if err != nil {
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode(), string(out))
	}
	require.NoError(t, ctx.Err())
	for _, line := range []string{
		"✓ live mesh peers: 1",
		"✓ x402 discovery responding",
		"✓ priced routes are published in x402 discovery, and ARC is enabled for BRC-121 and X-Bsv-Payment",
		"✓ mesh peer responding: " + httpAPI.URL,
	} {
		assertGatewayDoctorLine(t, string(out), line)
	}
}

func TestGatewayDoctorCLIProcess(t *testing.T) {
	path := os.Getenv("ANVIL_TEST_GATEWAY_DOCTOR_CONFIG")
	if path == "" {
		return
	}
	cmdDoctor([]string{"--no-fix", "-config", path})
}

func assertGatewayDoctorLine(t *testing.T, out, want string) {
	t.Helper()
	if !strings.Contains(out, want) {
		t.Errorf("doctor output has no %q", want)
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "live mesh peers") || strings.Contains(line, "discovery") ||
				strings.Contains(line, "mesh peer ") || strings.Contains(line, "config load") {
				t.Log(line)
			}
		}
	}
}

func TestGatewayDoctorPublicMeshFallback(t *testing.T) {
	for _, operatorAnswers := range []bool{true, false} {
		t.Run(fmt.Sprintf("operator_answers=%t", operatorAnswers), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/admin/doctor" && operatorAnswers:
					_, _ = w.Write([]byte(`{"results":[]}`))
				case r.URL.Path == "/mesh/status":
					_, _ = w.Write([]byte(`{"mesh":{"peers":2}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			cfg := &config.Config{}
			cfg.Node.APIListen = strings.TrimPrefix(server.URL, "http://")
			cfg.API.AuthToken = "test-token"
			results := doctorReportRegisteredHealth(cfg, baseDoctorInputs(cfg))
			for _, row := range results {
				if row.ID == "mesh.live_peers" {
					require.False(t, operatorAnswers)
					require.Equal(t, doctor.StatusOK, row.Status)
					require.Equal(t, 2, row.Fields["count"])
					return
				}
			}
			require.True(t, operatorAnswers, "public peer count was omitted when the operator report was unavailable")
		})
	}
}

func TestGatewayDoctorSeedProbeUsesMatchingAPI(t *testing.T) {
	cfg := &config.Config{}
	cfg.Overlay.NamedPeers = []string{"https://203.0.113.5", "https://MiXeD.example:8443"}
	cfg.BSV.HeaderFallbackPeers = []string{"https://[2001:db8::1]:8443/"}
	probe := baseDoctorInputs(cfg).SeedProbeURLs
	for _, tt := range []struct{ seed, want string }{
		{"ws://203.0.113.5:8333", "https://203.0.113.5/status"},
		{"ws://[2001:db8::1]:8333", "https://[2001:db8::1]:8443/status"},
		{"ws://[2001:0db8:0:0:0:0:0:1]:8333", "https://[2001:db8::1]:8443/status"},
		{"ws://mixed.example:8333", "https://MiXeD.example:8443/status"},
		{"ws://127.0.0.1:8333", "http://127.0.0.1:9333/status"},
	} {
		require.Equal(t, []string{tt.want}, probe(tt.seed), "seed %s", tt.seed)
	}
}

func TestGatewayDoctorEmptyWalletWarnings(t *testing.T) {
	for _, storageOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("storage=%t", storageOn), func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "wallet"), 0700))
			cfg, err := config.Parse([]byte(fmt.Sprintf(`
[node]
data_dir = %q
api_listen = "127.0.0.1:0"
public_url = "https://node.invalid"
[overlay]
enable_gasp_sync = false
[api]
payment_satoshis = 0
[storage]
enabled = %t
max_bytes = 1048576
min_free_bytes = 0
allow = "operator"
`, root, storageOn)))
			require.NoError(t, err)
			cfg.Identity.WIF = paymentTestWIF
			cfg.API.AuthToken = "test-token"
			headerStore, err := headers.NewStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = headerStore.Close() })
			rt := &nodeRuntime{
				headerStore: headerStore,
				cfg:         cfg, logger: newFederationTestLogger(), syncer: &headers.Syncer{},
				envStore: newGASPTestEnvelopeStore(t, root),
			}
			t.Cleanup(rt.close)
			rt.wireWallet()
			require.NotNil(t, rt.nodeWallet)
			rt.wireAPI()

			rec := httptest.NewRecorder()
			rt.srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			out := captureStdout(t, func() { doctorWalletReport(cfg, &anvilwallet.WalletSummary{}, false) })
			const statusWarning = "wallet has zero spendable outputs"
			if storageOn {
				require.Contains(t, rec.Body.String(), statusWarning)
				require.Contains(t, out, "⚠ wallet has 0 sats — storage adverts spend from it")
			} else {
				require.NotContains(t, rec.Body.String(), statusWarning)
				require.Contains(t, out, "ℹ wallet has 0 sats — nothing on this node spends from it")
			}
		})
	}
}

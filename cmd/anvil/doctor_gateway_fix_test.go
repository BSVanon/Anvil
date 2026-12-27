package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/storage"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	"github.com/stretchr/testify/require"
)

func TestGatewayDoctorConfiguredWalletSpenders(t *testing.T) {
	for _, tc := range []struct {
		name, config, want string
	}{
		{"closed selected topics", "[mesh]\nclosed = true\nunlisted = true\n[overlay]\npublish_topics = ['tm_sample']", "⚠ wallet has 0 sats — SHIP/SLAP adverts spend from it"},
		{"closed default publisher", "[mesh]\nclosed = true", "⚠ wallet has 0 sats — SHIP/SLAP adverts spend from it"},
		{"unadvertisable default publisher", "", "ℹ wallet has 0 sats — nothing on this node spends from it"},
		{"selected revocations", "[overlay]\npublish_topics = ['tm_sample']", "⚠ wallet has 0 sats — SHIP/SLAP adverts spend from it"},
		{"bonds only", "[mesh]\nmin_bond_sats = 10\n[bond]\nmin_sats = 10\n[wallet]\nbond_sats = 10\n[overlay]\nenable_gasp_sync = false", "ℹ wallet has 0 sats — nothing on this node spends from it"},
		{"channels only", "[channels]\nenabled = true\n[overlay]\nenable_gasp_sync = false", "ℹ wallet has 0 sats — nothing on this node spends from it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte("[node]\npublic_url = 'https://host.example'\n" + tc.config))
			require.NoError(t, err)
			if tc.name == "selected revocations" || tc.name == "unadvertisable default publisher" {
				cfg.Node.PublicURL = "http://127.0.0.1:9333"
			}
			if tc.name == "closed selected topics" {
				cfg.Overlay.NamedPeers = []string{"https://peer.example"}
			}
			out := captureStdout(t, func() { doctorWalletReport(cfg, &anvilwallet.WalletSummary{}, false) })
			require.Contains(t, out, tc.want)
		})
	}
}

func TestGatewayDoctorDisabledStorageWithUnexpiredFiles(t *testing.T) {
	root := t.TempDir()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
[node]
data_dir = %q
api_listen = "127.0.0.1:0"
public_url = "https://node.invalid"
[overlay]
enable_gasp_sync = false
[api]
payment_satoshis = 0
auth_token = "test-token"
[storage]
enabled = false
max_bytes = 1048576
min_free_bytes = 0
`, root)))
	require.NoError(t, err)
	cfg.Identity.WIF = paymentTestWIF
	require.NoError(t, os.Mkdir(filepath.Join(root, "wallet"), 0700))
	store, err := storage.Open(storage.OptionsFromConfig(cfg))
	require.NoError(t, err)
	reservation, err := store.Reserve(1, 60, time.Hour)
	require.NoError(t, err)
	_, err = store.Put(reservation.ID, strings.NewReader("x"), storage.PutMeta{RetentionMinutes: 60})
	require.NoError(t, err)
	require.NoError(t, store.Close())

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
	node := httptest.NewServer(rt.srv.Handler())
	t.Cleanup(node.Close)

	status := httpGet(node.URL + "/status")
	require.NotNil(t, status)
	require.Contains(t, fmt.Sprint(status["warnings"]), "wallet has zero spendable outputs")
	report := fetchDoctorOperatorResponse(cfg, node.URL)
	require.NotNil(t, report)
	out := captureStdout(t, func() {
		doctorWalletChecks(cfg, node.URL, cfg.API.AuthToken, doctorStorageHasFiles(report))
	})
	require.Contains(t, out, "⚠ wallet has 0 sats — storage adverts spend from it")
	for _, row := range doctorOperatorResults(report) {
		if row.ID == "wallet.balance" {
			require.Equal(t, doctor.StatusWarn, row.Status)
			return
		}
	}
	t.Fatal("operator report omitted wallet.balance")
}

func TestGatewayDoctorWithheldMeshFallbackAndPeerRetry(t *testing.T) {
	unresponsive := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(unresponsive.Close)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(peer.Close)

	for _, mode := range []string{"closed", "unlisted"} {
		t.Run(mode, func(t *testing.T) {
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/mesh/status" {
					_, _ = w.Write([]byte(`{"mesh":{"peers":0}}`))
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(node.Close)
			root := t.TempDir()
			file := filepath.Join(root, "node.toml")
			raw := fmt.Sprintf(`
[node]
data_dir = %q
api_listen = %q
[api]
auth_token = "test-token"
[bsv]
nodes = []
[mesh]
%s = true
seeds = ["ws://127.0.0.1:8333"]
[overlay]
named_peers = [%q, %q]
`, root, strings.TrimPrefix(node.URL, "http://"), mode, unresponsive.URL, peer.URL)
			require.NoError(t, os.WriteFile(file, []byte(raw), 0600))
			cfg, err := config.Load(file)
			require.NoError(t, err)
			inputs := baseDoctorInputs(cfg)
			inputs.LocalResults = doctorReportRegisteredHealth(cfg, inputs)
			inputs.LatestRelease = nil
			inputs.ChainInfoURL = ""
			inputs.ARCEnabled = false
			rows := make(map[string]doctor.Result)
			for _, result := range doctor.Collect(t.Context(), inputs).Results {
				rows[result.ID] = result
			}
			if row := rows["mesh.live_peers"]; row.Status != doctor.StatusSkipped || row.Code != doctor.CodeUnavailable || row.Fields["count"] != nil {
				t.Errorf("withheld mesh row = %+v", row)
			}
			if row := rows["mesh.seed"]; row.Status != doctor.StatusOK {
				t.Errorf("configured mesh seed = %+v", row)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			proc := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayDoctorCLIProcess$")
			proc.Env = append(os.Environ(), "ANVIL_TEST_GATEWAY_DOCTOR_CONFIG="+file)
			out, err := proc.CombinedOutput()
			if err != nil {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, 1, exit.ExitCode(), string(out))
			}
			require.NoError(t, ctx.Err())
			assertGatewayDoctorLine(t, string(out), "ℹ live mesh peers: withheld on a closed node (operator report unavailable)")
			assertGatewayDoctorLine(t, string(out), "✓ mesh peer responding: "+peer.URL)
		})
	}
}

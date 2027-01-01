package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func adminRouteValue(t *testing.T, srv *api.Server, token, path string) any {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("X-Anvil-Auth", token)
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, response.Body.String())
	}
	var value any
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func cliJSONValue(t *testing.T, run func()) any {
	t.Helper()
	output := captureStdout(t, run)
	var value any
	if err := json.Unmarshal([]byte(output), &value); err != nil {
		t.Fatalf("decode CLI JSON %q: %v", output, err)
	}
	return value
}

func TestAdminAndCLIMatchConfiguredPeerRoster(t *testing.T) {
	peerKey := "02" + strings.Repeat("ab", 32)
	const seed = "wss://peer.invalid/mesh"
	const overlay = "https://peer.invalid"
	empty := config.PeerRoster{Seeds: []string{}, AllowedPeers: []string{}, NamedPeers: []string{}, HeaderFallbackPeers: []string{}}
	populated := config.PeerRoster{Seeds: []string{seed}, AllowedPeers: []string{peerKey}, NamedPeers: []string{overlay}, HeaderFallbackPeers: []string{overlay}}
	for _, flag := range []string{"unset", "false", "true", "legacy-seed"} {
		t.Run(flag, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "node.toml")
			dataDir := filepath.Join(root, "data")
			var deploy gatewayDeployArgs
			if flag == "legacy-seed" {
				deploy.Peers = []gatewayPeer{{PubKey: peerKey, MeshURL: seed, OverlayURL: overlay}}
			}
			body := renderGatewayConfig("a", dataDir, root, "api.invalid", "gateway", deploy)
			if flag == "false" {
				body = strings.Replace(body, gatewayClosedGoldenLine, "\nclosed = false", 1)
			} else if flag != "true" {
				body = strings.Replace(body, gatewayClosedGoldenLine, "", 1)
			}
			if flag == "legacy-seed" {
				body = strings.Replace(body, "seeds = "+tomlStringArray([]string{seed}), "seeds = []", 1)
				if !strings.Contains(body, "\nseeds = []\n") {
					t.Fatal("legacy seed fixture must leave the main seed list empty")
				}
				legacy, _ := reflect.TypeFor[config.Config]().FieldByName("LegacyMesh")
				body += fmt.Sprintf("\n[%s]\nseeds = [%q]\n", legacy.Tag.Get("toml"), seed)
			}
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dataDir, 0750); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if flag != "legacy-seed" && len(cfg.BSV.HeaderFallbackPeers) == 0 {
				t.Fatal("expected a synthesized runtime header fallback")
			}
			store := settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
			srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{Mode: cfg.Node.Mode, Settings: store}})
			args := []string{"list", "-config", path}
			assertRoster := func(want config.PeerRoster, wantText string) {
				t.Helper()
				route := adminRouteValue(t, srv, "token", "/admin/peers").(map[string]any)
				delete(route, "applies")
				cliOutput := captureStdout(t, func() { cmdGatewayPeer(append(args, "-json")) })
				var cli gatewayPeerSettings
				var cliMap map[string]any
				if err := json.Unmarshal([]byte(cliOutput), &cli); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(cliOutput), &cliMap); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(route, cliMap) || !reflect.DeepEqual(cli.PeerRoster, want) {
					t.Fatalf("route roster = %v, CLI = %+v, want %+v", route, cli, want)
				}
				if got := captureStdout(t, func() { cmdGatewayPeer(args) }); got != wantText {
					t.Fatalf("gateway peer list = %q, want %q", got, wantText)
				}
			}
			mutate := func(method, path, body string) {
				t.Helper()
				request := httptest.NewRequest(method, path, strings.NewReader(body))
				request.Header.Set("X-Anvil-Auth", "token")
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				srv.Handler().ServeHTTP(response, request)
				if response.Code != http.StatusOK {
					t.Fatalf("%s %s = %d: %s", method, path, response.Code, response.Body.String())
				}
			}
			wantText := peerKey + "  " + seed + "  " + overlay + "\n"
			if flag == "legacy-seed" {
				assertRoster(populated, wantText)
				return
			}
			assertRoster(empty, "no peers configured\n")
			mutate(http.MethodPost, "/admin/peers", fmt.Sprintf(`{"pubkey":%q,"mesh_url":%q,"overlay_url":%q}`, peerKey, seed, overlay))
			assertRoster(populated, wantText)
			mutate(http.MethodDelete, "/admin/peers/"+peerKey, "")
			assertRoster(empty, "no peers configured\n")
		})
	}
}

func TestAdminRoutesMatchRealCLICommandPaths(t *testing.T) {
	root := t.TempDir()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	configPath := writeGatewayTestConfig(t, root, "api.invalid", key.Wif())
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Node.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(configPath, config.Config{}, func(data []byte) (any, error) { return config.Parse(data) })
	peerKey := "02" + strings.Repeat("55", 32)
	for _, assignment := range []string{
		`mesh.seeds=["wss://peer.invalid/mesh"]`, `mesh.allowed_peers=["` + peerKey + `"]`,
		`overlay.named_peers=["https://peer.invalid"]`, `bsv.header_fallback_peers=["https://peer.invalid"]`,
		`content.allow_origins=["` + strings.Repeat("0", 64) + `_0"]`,
	} {
		if _, err := store.SetAssignment(assignment, settings.OverlayLayer); err != nil {
			t.Fatal(err)
		}
	}
	rootSites := cfg.Gateway.SitesFile
	operatorSites := gateway.OperatorSitesFile(cfg.Node.DataDir)
	registrationSites := gateway.RegistrationFile(cfg.Node.DataDir)
	for path, body := range map[string]string{
		rootSites: "origin https://root.invalid\n", operatorSites: "origin https://overlay.invalid\n",
		registrationSites: "origin https://registration.invalid\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0640); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err = config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) == 0 {
		t.Fatal("parity fixture must contain a config warning")
	}
	deps, _, _ := automaticTestDeps(t)
	previousDepsProvider := autoUpdateDepsProvider
	autoUpdateDepsProvider = func() autoUpdateDeps { return deps }
	t.Cleanup(func() { autoUpdateDepsProvider = previousDepsProvider })
	runtime := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: filepath.Join(deps.scope.Path, "data")}}}
	identity := hex.EncodeToString(key.PubKey().Compressed())
	srv := api.NewServer(api.ServerConfig{
		AuthToken: cfg.API.AuthToken, NodeName: cfg.Node.Name, IdentityPub: identity,
		Admin: api.AdminConfig{
			Settings: store, Mode: cfg.Node.Mode, Warnings: cfg.Warnings,
			RootSitesFile: rootSites, OperatorSitesFile: operatorSites, RegistrationSitesFile: registrationSites,
			UpgradeStatus: runtime.adminConfig().UpgradeStatus,
		},
	})

	t.Run("settings", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdConfig([]string{"show", "-config", configPath}) })
		if route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/settings"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route settings != config show\nroute: %#v\nCLI: %#v", route, cli)
		}
	})
	t.Run("watch status", checkWatchCLIParity)
	t.Run("sites", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdGatewaySite([]string{"list", "-config", configPath, "-json"}) })
		if route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/sites"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route sites != gateway site list: route=%#v CLI=%#v", route, cli)
		}
	})
	t.Run("peers", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdGatewayPeer([]string{"list", "-config", configPath, "-json"}) }).(map[string]any)
		route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/peers").(map[string]any)
		delete(route, "applies")
		if !reflect.DeepEqual(route, cli) {
			t.Fatalf("route peers != gateway peer list: route=%#v CLI=%#v", route, cli)
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		targets, _, err := scanRootAutoServiceTargets(deps)
		if err != nil || len(targets) != 1 {
			t.Fatalf("upgrade targets=%v err=%v", targets, err)
		}
		writeTargetDesired(t, targets[0], updatepolicy.Desired{
			Enabled: true, DelaySeconds: 48 * 3600, Generation: 1, UpdatedAt: deps.now().Unix(),
		})
		if result := automaticPolicyRun(nil, deps); result.Result != "waiting" {
			t.Fatalf("root run = %+v", result)
		}
		cli := cliJSONValue(t, func() { cmdUpgradeAuto([]string{"status", "-json"}) })
		if route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/upgrade"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route upgrade != upgrade status: route=%#v CLI=%#v", route, cli)
		}
		observed := cli.(map[string]any)["observed"].(map[string]any)
		eligibleAt := formatAutoTime(deps.now().Add(23 * time.Hour))
		if observed["outcome"] != "waiting_delay" || observed["result"] != "waiting" ||
			observed["eligible_at"] != eligibleAt || observed["message"] != "the release delay has not elapsed" {
			t.Fatalf("observed = %#v, eligibility should be %s", observed, eligibleAt)
		}
		status := captureStdout(t, func() { cmdUpgradeAuto([]string{"status"}) })
		for _, line := range []string{"Result: waiting", "Eligible at: " + eligibleAt, "Message: the release delay has not elapsed"} {
			if !strings.Contains(status, line+"\n") {
				t.Errorf("missing %q in %s", line, status)
			}
		}
	})
	t.Run("node identity", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdInfo([]string{"-config", configPath, "-json"}) }).(map[string]any)
		route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/node").(map[string]any)
		if route["identity_key"] != cli["identity_key"] {
			t.Fatalf("route identity = %#v, info identity = %#v", route["identity_key"], cli["identity_key"])
		}
	})
	t.Run("doctor warnings", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdDoctor([]string{"-config", configPath, "-no-fix", "-json"}) }).(map[string]any)
		route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/doctor").(map[string]any)
		if !reflect.DeepEqual(route["config_warnings"], cli["warnings"]) {
			t.Fatalf("route config warnings = %#v, doctor warnings = %#v", route["config_warnings"], cli["warnings"])
		}
		if runtime, ok := route["runtime_warnings"].([]any); !ok || len(runtime) != 0 {
			t.Fatalf("route runtime warnings = %#v, want empty daemon-only superset", route["runtime_warnings"])
		}
	})
	t.Run("tx folder", func(t *testing.T) {
		raw := cliTestTx(101)
		for _, tc := range []struct {
			name  string
			max   int64
			min   int64
			raw   []byte
			want  txsource.ResultStatus
			setup func(t *testing.T, folder, txid string, raw []byte)
		}{
			{name: "written", max: 1024, raw: raw, want: txsource.StatusWritten},
			{name: "exists", max: 1024, raw: raw, want: txsource.StatusExists, setup: putTxFolderParityFile},
			{name: "repaired", max: 1024, raw: raw, want: txsource.StatusRepaired, setup: corruptTxFolderParityFile},
			{name: "invalid", max: 1024, raw: []byte("not a transaction"), want: txsource.StatusInvalid},
			{name: "too_large", max: 3, raw: raw, want: txsource.StatusTooLarge},
			{name: "no_space", max: 1024, min: 1 << 62, raw: raw, want: txsource.StatusNoSpace},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dataDir := t.TempDir()
				routeFolder := filepath.Join(dataDir, "route")
				cliFolder := filepath.Join(dataDir, "cli")
				txid := txsource.TxID(tc.raw)
				for _, folder := range []string{routeFolder, cliFolder} {
					if err := os.Mkdir(folder, 0o750); err != nil {
						t.Fatal(err)
					}
					if tc.setup != nil {
						tc.setup(t, folder, txid, tc.raw)
					}
				}
				route := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{
					TxFolder: routeFolder, DataDir: dataDir, TxFolderMaxBytes: tc.max, TxFolderMinFreeBytes: tc.min,
				}})
				body := `{"txs":["` + hex.EncodeToString(tc.raw) + `"]}`
				request := httptest.NewRequest(http.MethodPost, "/admin/tx", strings.NewReader(body))
				request.Header.Set("X-Anvil-Auth", "token")
				response := httptest.NewRecorder()
				route.Handler().ServeHTTP(response, request)
				if response.Code != http.StatusOK {
					t.Fatalf("route add = %d %s", response.Code, response.Body.String())
				}
				var routeResults []txsource.PutResult
				if err := json.Unmarshal(response.Body.Bytes(), &routeResults); err != nil || len(routeResults) != 1 {
					t.Fatalf("decode route batch = %v: %s", err, response.Body.String())
				}

				input := filepath.Join(dataDir, "input.tx")
				if err := os.WriteFile(input, tc.raw, 0o600); err != nil {
					t.Fatal(err)
				}
				value, err := runTxFolder([]string{"add", "-config", writeTxFolderCLIConfigWithMin(t, dataDir, cliFolder, tc.max, tc.min), input})
				if err != nil {
					t.Fatal(err)
				}
				cliResult := value.([]txsource.PutResult)
				if len(cliResult) != 1 || !reflect.DeepEqual(routeResults[0], cliResult[0]) {
					t.Fatalf("route add = %#v, CLI add = %#v", routeResults, cliResult)
				}
				if routeResults[0].Status != tc.want {
					t.Fatalf("route and CLI status = %q, want %q", routeResults[0].Status, tc.want)
				}
				if tc.name == "too_large" && (routeResults[0].TxID != "" || cliResult[0].TxID != "") {
					t.Fatalf("oversize txids = route %q, CLI %q; want empty", routeResults[0].TxID, cliResult[0].TxID)
				}
			})
		}

		dataDir := t.TempDir()
		folder := filepath.Join(dataDir, "transactions")
		if err := os.Mkdir(folder, 0o750); err != nil {
			t.Fatal(err)
		}
		checkRaw := cliTestTx(103)
		checkID := txsource.TxID(checkRaw)
		if _, err := txsource.NewFolderWriter(folder, 1024, 0).Put(checkID, checkRaw); err != nil {
			t.Fatal(err)
		}
		route := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{TxFolder: folder, DataDir: dataDir, TxFolderMaxBytes: 1024}})
		configPath := writeTxFolderCLIConfig(t, dataDir, folder, 1024)
		for _, tc := range []struct {
			routePath string
			cliArgs   []string
		}{
			{"/admin/tx/" + checkID, []string{"check", "-config", configPath, checkID}},
			{"/admin/tx", []string{"list", "-config", configPath}},
		} {
			if got, want := adminRouteValue(t, route, "token", tc.routePath), cliJSONValue(t, func() { cmdTxFolder(tc.cliArgs) }); !reflect.DeepEqual(got, want) {
				t.Fatalf("route %s = %#v, CLI = %#v", tc.routePath, got, want)
			}
		}
	})
}

func putTxFolderParityFile(t *testing.T, folder, txid string, raw []byte) {
	t.Helper()
	if result, err := txsource.NewFolderWriter(folder, 1024, 0).Put(txid, raw); err != nil || result.Status != txsource.StatusWritten {
		t.Fatalf("setup Put = %#v, %v", result, err)
	}
}

func corruptTxFolderParityFile(t *testing.T, folder, txid string, _ []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(folder, txid+".tx"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
}

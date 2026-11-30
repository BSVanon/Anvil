package main

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/gateway"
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
	identity := hex.EncodeToString(key.PubKey().Compressed())
	srv := api.NewServer(api.ServerConfig{
		AuthToken: cfg.API.AuthToken, NodeName: cfg.Node.Name, IdentityPub: identity,
		Admin: api.AdminConfig{
			Settings: store, Mode: cfg.Node.Mode, Warnings: cfg.Warnings,
			RootSitesFile: rootSites, OperatorSitesFile: operatorSites, RegistrationSitesFile: registrationSites,
			UpgradeStatus: func() (any, error) { return automaticUpdateStatus(deps) },
		},
	})

	t.Run("settings", func(t *testing.T) {
		cli := cliJSONValue(t, func() { cmdConfig([]string{"show", "-config", configPath}) })
		if route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/settings"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route settings != config show\nroute: %#v\nCLI: %#v", route, cli)
		}
	})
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
		cli := cliJSONValue(t, func() { cmdUpgradeAuto([]string{"status", "-json"}) })
		if route := adminRouteValue(t, srv, cfg.API.AuthToken, "/admin/upgrade"); !reflect.DeepEqual(route, cli) {
			t.Fatalf("route upgrade != upgrade status: route=%#v CLI=%#v", route, cli)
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
}

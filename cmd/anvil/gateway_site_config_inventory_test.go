package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func TestWireGatewaySiteConfigInventoryAllSources(t *testing.T) {
	// Isolate the replacement system resolver from the rest of cmd/anvil.
	const child = "ANVIL_TEST_SITE_CONFIG_INVENTORY_CHILD"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWireGatewaySiteConfigInventoryAllSources$")
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("inventory test subprocess: %v\n%s", err, output)
		}
		return
	}

	wallet := ordtracktest.NewWallet(t)
	store := ordtracktest.NewStore()
	inscribe := func(mediaType, body string) string {
		tx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription(mediaType, []byte(body))})
		store.Add(tx)
		return tx.TxID().String()
	}
	index := inscribe("text/html", "site index")
	siteConfig := inscribe("text/plain", `{"v":1,"headers":{"Referrer-Policy":"no-referrer"}}`)
	site := inscribe("ord-fs/json", fmt.Sprintf(`{"index.html":"%s_0","_anvil/site.json":"%s_0"}`, index, siteConfig))
	useSiteConfigTestDNS(t, site+"_0")

	for _, start := range []string{"first start", "corrupt rebuild"} {
		t.Run(start, func(t *testing.T) {
			dir := t.TempDir()
			hosts := []string{"root.example", "overlay.example", "registered.example"}
			rootSites := filepath.Join(dir, "gateway-sites.conf")
			for i, path := range []string{rootSites, gateway.OperatorSitesFile(dir), gateway.RegistrationFile(dir)} {
				if err := os.WriteFile(path, []byte("domain "+hosts[i]+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if start == "corrupt rebuild" {
				inventoryDir := filepath.Join(dir, "gateway")
				if err := os.Mkdir(inventoryDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(inventoryDir, "site_config_inventory.json"), []byte("{broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := config.Parse([]byte("[gateway]\nenabled = true\napi_host = \"api.example\"\n"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Node.DataDir, cfg.Gateway.SitesFile = dir, rootSites
			source := &siteConfigCountingSource{rawSource: rawSource{store}, configTxID: siteConfig}
			srv := api.NewServer(api.ServerConfig{P2PTxSource: source})
			t.Cleanup(srv.Close)
			handler, _ := prepareGatewayHandler(t.Context(), cfg, srv, quietLogger, nil, nil, nil, nil)
			for _, host := range hosts {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil))
				if response.Code != http.StatusOK || response.Body.String() != "site index" {
					t.Fatalf("%s: unexpected response %d %q", host, response.Code, response.Body)
				}
				if got := response.Header().Get("Referrer-Policy"); got != "" {
					t.Errorf("%s: applied config header %q", host, got)
				}
			}
			if got := source.configFetches.Load(); got != 0 {
				t.Errorf("site config fetches = %d, want 0", got)
			}
			diagnostics := make(map[string]string)
			for _, diagnostic := range handler.(*gateway.Router).Sites.SiteConfigDiagnostics() {
				diagnostics[diagnostic.Host] = diagnostic.Code
			}
			for _, host := range hosts {
				if got := diagnostics[host]; got != "existing_not_enabled" {
					t.Errorf("%s: diagnostic = %q, want existing_not_enabled", host, got)
				}
			}
			if start == "corrupt rebuild" && diagnostics[""] != "inventory_reset" {
				t.Errorf("inventory diagnostic = %q, want inventory_reset", diagnostics[""])
			}
		})
	}

	for _, tc := range []struct {
		name    string
		source  int
		corrupt bool
	}{
		{name: "invalid overlay on first start", source: 1},
		{name: "invalid overlay during corrupt rebuild", source: 1, corrupt: true},
		{name: "invalid root on first start", source: 0},
		{name: "invalid registrations on first start", source: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const legacy = "legacy.example"
			dir := t.TempDir()
			root := filepath.Join(dir, "gateway-sites.conf")
			overlay := gateway.OperatorSitesFile(dir)
			registrations := gateway.RegistrationFile(dir)
			paths := []string{root, overlay, registrations}
			valid := []string{"domain " + legacy + "\n", "", ""}
			for i, path := range paths {
				body := valid[i]
				if i == tc.source {
					body += "invalid line\n"
				}
				require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			}
			inventory := filepath.Join(dir, "gateway", "site_config_inventory.json")
			if tc.corrupt {
				require.NoError(t, os.Mkdir(filepath.Dir(inventory), 0700))
				require.NoError(t, os.WriteFile(inventory, []byte("{broken"), 0600))
			}
			start := func(enabled []string) (http.Handler, *siteConfigCountingSource) {
				cfg, err := config.Parse([]byte("[gateway]\nenabled = true\napi_host = \"api.example\"\n"))
				require.NoError(t, err)
				cfg.Node.DataDir, cfg.Gateway.SitesFile = dir, root
				if enabled != nil {
					cfg.Gateway.SiteConfigSites = enabled
				}
				source := &siteConfigCountingSource{rawSource: rawSource{store}, configTxID: siteConfig}
				srv := api.NewServer(api.ServerConfig{P2PTxSource: source, AuthToken: "test-token", Admin: api.AdminConfig{
					RootSitesFile: root, OperatorSitesFile: overlay, RegistrationSitesFile: registrations,
				}})
				t.Cleanup(srv.Close)
				handler, _ := prepareGatewayHandler(t.Context(), cfg, srv, quietLogger, nil, nil, nil, nil)
				return handler, source
			}
			request := func(handler http.Handler, method, url, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, url, strings.NewReader(body))
				if req.Host == "api.example" {
					req.Header.Set("Authorization", "Bearer test-token")
					req.Header.Set("Content-Type", "application/json")
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, req)
				return response
			}
			assertLegacy := func(handler http.Handler, source *siteConfigCountingSource, status int) {
				t.Helper()
				response := request(handler, http.MethodGet, "https://"+legacy+"/", "")
				require.Equal(t, status, response.Code, response.Body.String())
				if status == http.StatusOK {
					require.Equal(t, "site index", response.Body.String())
				}
				assert.Empty(t, response.Header().Get("Referrer-Policy"))
				assert.Zero(t, source.configFetches.Load())
			}
			assertInventoryDeferred := func() {
				t.Helper()
				raw, err := os.ReadFile(inventory)
				if tc.corrupt {
					assert.NoError(t, err)
					assert.Equal(t, "{broken", string(raw))
				} else {
					assert.ErrorIs(t, err, os.ErrNotExist)
				}
			}
			var enabled []string
			if tc.corrupt {
				enabled = []string{legacy}
			}
			first, firstSource := start(enabled)
			assertLegacy(first, firstSource, http.StatusNotFound)
			assertInventoryDeferred()
			response := request(first, http.MethodGet, "https://api.example/admin/doctor", "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var report struct{ Results []doctor.Result }
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))
			var issues []map[string]any
			for _, row := range report.Results {
				if row.ID == doctor.GatewaySiteConfigID && row.Status == doctor.StatusWarn {
					issues = append(issues, row.Fields)
				}
			}
			assert.Equal(t, []map[string]any{{"code": "inventory_unwritten", "count": float64(1)}}, issues)

			require.NoError(t, os.WriteFile(paths[tc.source], []byte(valid[tc.source]), 0600))
			response = request(first, http.MethodPost, "https://api.example/admin/sites", `{"entry":"added.example"}`)
			require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
			assertLegacy(first, firstSource, http.StatusOK)
			assertInventoryDeferred()

			second, secondSource := start(nil)
			assertLegacy(second, secondSource, http.StatusOK)
			raw, err := os.ReadFile(inventory)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"legacy.example"`)
		})
	}
}

type siteConfigCountingSource struct {
	rawSource
	configTxID    string
	configFetches atomic.Int32
}

func (s *siteConfigCountingSource) FetchRawTx(txid string) (string, error) {
	if txid == s.configTxID {
		s.configFetches.Add(1)
	}
	return s.rawSource.FetchRawTx(txid)
}

func useSiteConfigTestDNS(t *testing.T, origin string) {
	t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, peer, err := socket.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var message dnsmessage.Message
			if message.Unpack(buf[:n]) != nil || len(message.Questions) != 1 {
				continue
			}
			question := message.Questions[0]
			message.Response = true
			message.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.TXTResource{TXT: []string{"ordfs=" + origin}},
			}}
			reply, err := message.Pack()
			if err == nil {
				_, _ = socket.WriteToUDP(reply, peer)
			}
		}
	}()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", socket.LocalAddr().String())
	}}
}

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/gateway"
)

type scopeCLIContent struct{ bodies map[string]string }

func (c scopeCLIContent) Inscription(_ context.Context, txid string, vout int) ([]byte, string, error) {
	return []byte(c.bodies[txid+"_"+strconv.Itoa(vout)]), "text/html", nil
}

func newScopeCLIServer(t *testing.T, children int, retryFirst bool) (string, string, string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	origin := strings.Repeat("a", 64) + "_0"
	bodies := make(map[string]string, children+1)
	references := make([]string, children)
	for i := range references {
		outpoint := fmt.Sprintf("%064x_0", i+1)
		references[i] = "/content/" + outpoint
		bodies[outpoint] = "<html></html>"
	}
	bodies[origin] = "<html>" + strings.Join(references, " ") + "</html>"
	sitesPath := filepath.Join(t.TempDir(), "gateway-sites.conf")
	if err := os.WriteFile(sitesPath, []byte("origin "+origin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := gateway.NewPolicy(gateway.NewAllowlist(sitesPath, "", slog.Default()), nil)
	reporter := gateway.NewSiteHandler(gateway.SiteHandlerConfig{Policy: policy, Content: scopeCLIContent{bodies: bodies}, ContentScope: "site"})
	var requests atomic.Int32
	var pageLimit atomic.Int32
	var server *api.Server
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestNumber := requests.Add(1)
		if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
			pageLimit.Store(int32(limit))
		}
		if retryFirst && requestNumber == 1 {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"scope_scanning","error":"Scope scan is still running."}`))
			return
		}
		server.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(testServer.Close)
	configPath, token, _ := walletTestConfig(t, testServer.URL)
	server = api.NewServer(api.ServerConfig{AuthToken: token})
	server.SetGatewayScopeReporter(reporter)
	return configPath, token, origin, &requests, &pageLimit
}

func scopeCLIRouteBody(t *testing.T, configPath, token, origin string) []byte {
	t.Helper()
	cfg, err := loadConfigCLI(configPath)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1"+normalizePort(cfg.Node.APIListen)+"/admin/sites/"+origin+"/scope", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("route status = %d", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestGatewaySiteScopeCLIJSONPrintsRouteBody(t *testing.T) {
	configPath, token, origin, _, _ := newScopeCLIServer(t, 3, false)
	want := scopeCLIRouteBody(t, configPath, token, origin)
	got := captureStdout(t, func() {
		cmdGatewaySiteScope([]string{origin, "--json", "--config", configPath})
	})
	if got != string(want) {
		t.Fatalf("CLI JSON = %q, want route body %q", got, string(want))
	}
}

func TestGatewaySiteScopeCLIAllPagesAndRetries(t *testing.T) {
	configPath, _, origin, requests, pageLimit := newScopeCLIServer(t, 1001, true)
	oldWait := gatewaySiteScopeRetryWait
	gatewaySiteScopeRetryWait = func(time.Duration) { time.Sleep(time.Millisecond) }
	t.Cleanup(func() { gatewaySiteScopeRetryWait = oldWait })

	result, _, _, err := runGatewaySiteScope([]string{origin, "--all", "--config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	scope, ok := result["scope"].(map[string]any)
	if !ok {
		t.Fatalf("scope = %#v", result["scope"])
	}
	outpoints, ok := scope["outpoints"].([]any)
	if !ok || len(outpoints) != 1002 || scope["next"] != "" {
		t.Fatalf("all result = %#v", scope)
	}
	if got := pageLimit.Load(); got != maxGatewaySiteScopePageLimit {
		t.Fatalf("page limit = %d, want %d", got, maxGatewaySiteScopePageLimit)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want one retry and one maximum-size page", got)
	}
}

func TestGatewaySiteScopeCLIRetryLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"scope_scanning"}`))
	}))
	t.Cleanup(server.Close)
	configPath, _, _ := walletTestConfig(t, server.URL)
	cfg, err := loadConfigCLI(configPath)
	if err != nil {
		t.Fatal(err)
	}
	oldWait := gatewaySiteScopeRetryWait
	gatewaySiteScopeRetryWait = func(time.Duration) {}
	t.Cleanup(func() { gatewaySiteScopeRetryWait = oldWait })
	if _, _, err := gatewaySiteScopeCall(cfg, "/admin/sites/"+strings.Repeat("a", 64)+"_0/scope"); err == nil {
		t.Fatal("expected bounded retry error")
	}
	if got := calls.Load(); got != maxGatewaySiteScopeRetries+1 {
		t.Fatalf("retry calls = %d, want %d", got, maxGatewaySiteScopeRetries+1)
	}
}

func TestGatewaySiteScopeSummaryPrintsSiteMap(t *testing.T) {
	base := map[string]any{
		"origin": "o", "latest": "l", "versions": []any{"o"},
		"scope":  map[string]any{"state": "complete", "truncated_by": []any{}, "total": 1.0},
		"limits": map[string]any{"max_depth": 4.0, "max_outpoints": 2000.0, "max_bytes": 1.0, "source": "node"},
	}
	var plain strings.Builder
	base["site_map"] = map[string]any{"present": false, "valid": false, "entries": 0.0, "error": ""}
	printGatewaySiteScope(&plain, base)
	if strings.Contains(plain.String(), "site map") {
		t.Fatalf("plain site printed a site map line:\n%s", plain.String())
	}
	var invalid strings.Builder
	base["site_map"] = map[string]any{"present": true, "valid": false, "entries": 0.0, "error": "duplicate key"}
	printGatewaySiteScope(&invalid, base)
	if !strings.Contains(invalid.String(), "site map valid false entries 0 error duplicate key\n") {
		t.Fatalf("invalid map summary:\n%s", invalid.String())
	}
	var unchecked strings.Builder
	base["site_map"] = map[string]any{"present": false, "valid": false, "entries": 0.0, "error": "fetch failed"}
	printGatewaySiteScope(&unchecked, base)
	if !strings.Contains(unchecked.String(), "site map not checked: fetch failed\n") {
		t.Fatalf("unchecked map summary:\n%s", unchecked.String())
	}
}

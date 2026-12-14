package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestGatewaySiteLimitsCLIAndAPIParity(t *testing.T) {
	dir := t.TempDir()
	origin := strings.Repeat("a", 64) + "_0"
	root := filepath.Join(dir, "root.conf")
	cliLimits := filepath.Join(dir, "cli-limits.conf")
	apiLimits := filepath.Join(dir, "api-limits.conf")
	if err := os.WriteFile(root, []byte("origin "+origin+"\n"), 0640); err != nil {
		t.Fatal(err)
	}
	entry, _ := sitesfile.ParseEntry(origin)
	srv := api.NewServer(api.ServerConfig{AuthToken: "token", Admin: api.AdminConfig{RootSitesFile: root, SiteLimitsFile: apiLimits}})
	call := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/admin/sites/"+origin+"/scope-limits", strings.NewReader(body))
		req.Header.Set("X-Anvil-Auth", "token")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	limits := gateway.SiteScopeLimits{MaxDepth: intPointer(8), MaxOutpoints: intPointer(5000)}
	if err := gatewaySiteLimitsChange(root, "", "", cliLimits, entry, limits, false); err != nil {
		t.Fatal(err)
	}
	if rec := call(http.MethodPut, `{"max_depth":8,"max_outpoints":5000}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	assertSameLimitsFile(t, cliLimits, apiLimits)
	if err := gatewaySiteLimitsChange(root, "", "", cliLimits, entry, gateway.SiteScopeLimits{}, true); err != nil {
		t.Fatal(err)
	}
	if rec := call(http.MethodDelete, ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	assertSameLimitsFile(t, cliLimits, apiLimits)
}

func intPointer(v int) *int { return &v }

func assertSameLimitsFile(t *testing.T, left, right string) {
	t.Helper()
	a, err := os.ReadFile(left)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(right)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("limits files differ: %q != %q", a, b)
	}
}

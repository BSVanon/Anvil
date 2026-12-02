package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWithheldSendsIsOperatorOnly(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.Admin.Mode = "node" })
	admin := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/admin/node", nil)
	request.Header.Set("X-Anvil-Auth", "test-token")
	srv.Handler().ServeHTTP(admin, request)
	var response map[string]any
	if admin.Code != http.StatusOK || json.Unmarshal(admin.Body.Bytes(), &response) != nil {
		t.Fatalf("admin node response = %d %q", admin.Code, admin.Body.String())
	}
	vector, ok := response["withheld_sends"].(map[string]any)
	if !ok || len(vector) != 8 {
		t.Fatalf("withheld_sends = %#v, want fixed eight-key vector", response["withheld_sends"])
	}
	unauthenticated := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/admin/node", nil))
	if unauthenticated.Code != http.StatusUnauthorized || strings.Contains(unauthenticated.Body.String(), "withheld_sends") {
		t.Fatalf("unauthenticated admin response = %d %q", unauthenticated.Code, unauthenticated.Body.String())
	}
	for _, path := range []string{"/status", "/mesh/status", "/stats", "/.well-known/x402"} {
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(recorder.Body.String(), "withheld_sends") {
			t.Fatalf("public route %s exposed withheld_sends: %s", path, recorder.Body.String())
		}
	}

}

func TestNoOtherAPISourceCanExposeWithheldCounters(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	dir := filepath.Dir(current)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") || entry.Name() == "admin_node.go" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "withheld_sends") || strings.Contains(string(body), "withheld.Snapshot") {
			t.Fatalf("%s can expose operator-only withheld counters", entry.Name())
		}
	}
}

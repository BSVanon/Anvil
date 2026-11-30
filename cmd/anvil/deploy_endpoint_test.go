package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixedAddr string

func (a fixedAddr) Network() string { return "test" }
func (a fixedAddr) String() string  { return string(a) }

func TestExplorerHostResolutionOrder(t *testing.T) {
	local := []fixedAddr{"127.0.0.1/8", "10.23.45.67/24"}
	tests := []struct {
		name, gateway, publicURL, want string
		local                          []fixedAddr
	}{
		{"gateway first", "gateway.example.invalid:443", "https://public.example.invalid/path", "gateway.example.invalid", local},
		{"public URL second", "", "https://public.example.invalid:9444/path", "public.example.invalid", local},
		{"local global unicast third", "", "", "10.23.45.67", local},
		{"placeholder fallback", "", "", "<your-ip>", []fixedAddr{"127.0.0.1/8", "169.254.2.3/16"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			addresses := make([]net.Addr, len(test.local))
			for i := range test.local {
				addresses[i] = test.local[i]
			}
			if got := resolveExplorerHost(test.gateway, test.publicURL, addresses); got != test.want {
				t.Fatalf("resolveExplorerHost()=%q want %q", got, test.want)
			}
		})
	}
}

func TestHealthCheckHasOverallDeadline(t *testing.T) {
	started := time.Now()
	if healthCheck("http://127.0.0.1:1/status", 100*time.Millisecond) {
		t.Fatal("unreachable health endpoint reported healthy")
	}
	if elapsed := time.Since(started); elapsed > 750*time.Millisecond {
		t.Fatalf("health check exceeded its overall deadline: %v", elapsed)
	}
}

func TestHealthCheckUsesResolvedNonDefaultEndpoint(t *testing.T) {
	server := newLoopbackTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/status" {
			t.Errorf("path=%q", request.URL.Path)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer server.Close()
	statusURL := strings.TrimSuffix(server.URL, "/") + "/status"
	if !healthCheck(statusURL, time.Second) {
		t.Fatalf("resolved endpoint %s was not checked", statusURL)
	}
}

func TestGuidedLayoutPreservesResolvedNonWildcardHost(t *testing.T) {
	dir := t.TempDir()
	plan, err := resolveDeployPlan("standard", "a", dir, filepath.Join(dir, "data"), filepath.Join(dir, "opt"), "", "node", "", "", gatewayDeployArgs{}, []string{`node.api_listen="127.0.0.2:9444"`})
	if err != nil {
		t.Fatal(err)
	}
	if plan.statusURL != "http://127.0.0.2:9444/status" {
		t.Fatalf("deploy health endpoint=%q", plan.statusURL)
	}
	if err := os.WriteFile(filepath.Join(dir, "node-a.toml"), []byte(plan.configContent), 0o600); err != nil {
		t.Fatal(err)
	}
	layout, err := loadGuidedLayout(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if layout.statusURL != "http://127.0.0.2:9444/status" || layout.apiBase != "http://127.0.0.2:9444" {
		t.Fatalf("resolved layout=%+v", layout)
	}
}

func newLoopbackTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("sandbox does not allow a loopback listener: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	return server
}

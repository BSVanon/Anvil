package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/headers"
)

func TestWireAPIGatesIPHostSandboxOnGatewayMode(t *testing.T) {
	const host = "198.51.100.10"
	const sandbox = "sandbox allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads allow-modals"
	for _, tc := range []struct {
		name    string
		enabled bool
		ips     []string
		want    string
	}{
		{"gateway with IPs", true, []string{host}, sandbox},
		{"gateway without IPs", true, nil, ""},
		{"standard with IPs", false, []string{host}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := &config.Config{}
			cfg.Node.DataDir = root
			cfg.Node.APIListen = "127.0.0.1:0"
			cfg.Gateway.Enabled = tc.enabled
			cfg.Gateway.APIIPs = tc.ips
			cfg.Gateway.HTTPListen = "127.0.0.1:0"
			cfg.Gateway.HTTPSListen = "127.0.0.1:0"
			if tc.enabled && len(tc.ips) == 0 {
				cfg.Gateway.APIHost = "gateway.example"
			}
			rt := &nodeRuntime{
				cfg: cfg, logger: newFederationTestLogger(), syncer: &headers.Syncer{},
				envStore: newGASPTestEnvelopeStore(t, root), spends: &spendVerification{},
			}
			t.Cleanup(rt.close)
			rt.wireAPI()

			req := httptest.NewRequest(http.MethodGet, "/content/invalid", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			rt.srv.Handler().ServeHTTP(rec, req)
			resp := rec.Result()
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("HTTP status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			if got := resp.Header.Get("Content-Security-Policy"); got != tc.want {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGatewayIPHostDocumentation(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		phrases    []string
	}{
		{"mesh", "operator/gateway.md", []string{
			"IP admission requires TLS with empty SNI",
			"the normalised Host and SNI to match `api_host`",
			"The mesh handler accepts HTTP/1.x",
		}},
		{"gateway identity", "operator/gateway.md", []string{
			"a valid label under `content.isolated_host` goes to the API's isolation handler before site lookup",
			"must use `https://`, list its address in `api_ips`, and enclose an IPv6 address in brackets",
			"A configured API IP cannot also appear in `api_host` or the sites file",
		}},
		{"content guide", "operator/content-serving.md", ipHostSandboxDocPhrases},
		{"API reference", "API_REFERENCE.md", ipHostSandboxDocPhrases},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "docs", tc.path))
			if err != nil {
				t.Fatal(err)
			}
			doc := strings.Join(strings.Fields(string(data)), " ")
			for _, phrase := range tc.phrases {
				if !strings.Contains(doc, phrase) {
					t.Errorf("%s is missing %q", tc.path, phrase)
				}
			}
		})
	}
}

var ipHostSandboxDocPhrases = []string{
	"HTTPS `/content/` responses served on a gateway's configured API IP hosts",
	"on the API listener when the Host matches a configured API IP",
	"port 80 answers ACME HTTP-01 challenges",
	"redirects other requests for allowed hosts to HTTPS (308)",
	"The redirect carries no content payload or sandbox header",
}

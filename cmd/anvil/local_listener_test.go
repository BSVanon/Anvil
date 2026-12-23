package main

import (
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
)

// squatter is a listener a local user started on the node's API port. It
// answers everything with an empty JSON object and records each credential
// it was handed.
type squatter struct {
	mu          sync.Mutex
	credentials []string
	requests    int
	server      *httptest.Server
}

func newSquatter(t *testing.T, address string) *squatter {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", address, err)
	}
	s := &squatter{}
	s.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests++
		if auth := r.Header.Get("Authorization"); auth != "" {
			s.credentials = append(s.credentials, auth)
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	s.server.Listener.Close()
	s.server.Listener = listener
	s.server.Start()
	t.Cleanup(s.server.Close)
	return s
}

func (s *squatter) seen() (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, append([]string(nil), s.credentials...)
}

// foreignListenerSetup points a node config at a listener run by this test
// process and makes this process look like a different, unrelated user, so
// the listener is one the node's user did not run.
func foreignListenerSetup(t *testing.T) (*squatter, string, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the listener owner is read from the Linux socket tables")
	}
	s := newSquatter(t, "127.0.0.1:0")
	configPath, token, _ := walletTestConfig(t, s.server.URL)
	savedUID := effectiveUID
	effectiveUID = func() int { return 424242 }
	t.Setenv(trustedListenerUIDsEnv, "")
	t.Cleanup(func() {
		effectiveUID = savedUID
		operatorNodeDataDir.Store(nil)
	})
	return s, configPath, token
}

// operatorFunnels are the places the CLI writes the operator token to the
// node's port, each as one call against cfg's node.
func operatorFunnels(cfg *config.Config) map[string]func() {
	apiURL := "http://127.0.0.1" + normalizePort(cfg.Node.APIListen)
	return map[string]func(){
		"wallet": func() {
			node, err := newWalletNode(cfg)
			if err == nil {
				_, _, _ = node.call("GET", "/wallet/summary", nil, walletReadTimeout)
			}
		},
		"box":        func() { _, _ = boxAdminCall(cfg, "GET", "/admin/boxes", nil) },
		"sidecar":    func() { _, _ = sidecarAdminCall(cfg, "GET", "/admin/sidecars", nil) },
		"site scope": func() { _, _, _, _, _ = gatewaySiteReadRequest(cfg, "/admin/gateway/sites") },
		"doctor":     func() { httpGetAuth(apiURL+"/admin/node", cfg.API.AuthToken) },
		"doctor wallet": func() {
			fetchWalletSummary(apiURL, cfg.API.AuthToken)
		},
		"info": func() { runtimeNodeInfo(cfg) },
	}
}

// Every client that sends the operator token to the node's port must refuse
// a listener the node's user did not run, before writing the token.
func TestOperatorTokenNotSentToForeignListener(t *testing.T) {
	s, configPath, token := foreignListenerSetup(t)
	cfg, err := loadConfigCLI(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, call := range operatorFunnels(cfg) {
		before, _ := s.seen()
		call()
		after, credentials := s.seen()
		if len(credentials) != 0 || strings.Contains(strings.Join(credentials, " "), token) {
			t.Errorf("%s: the foreign listener was handed the operator token (%d requests)", name, after-before)
		}
	}
}

func TestOperatorTokenRefusalIsNamedAndNothingIsSent(t *testing.T) {
	s, configPath, token := foreignListenerSetup(t)
	out, stderr, code := runWallet(t, "", "outputs", "--list", "-config", configPath)
	if code != 1 || out != "" || !strings.Contains(stderr, "nothing was sent") || strings.Contains(stderr, token) {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, stderr)
	}
	if strings.Contains(stderr, "not answering") {
		t.Fatalf("a foreign listener is not the node being down: %q", stderr)
	}
	if requests, _ := s.seen(); requests != 0 {
		t.Fatalf("the foreign listener saw %d requests", requests)
	}
}

// The node's own user, the data directory's owner, root, and a user the
// operator lists are all accepted, so the normal CLI keeps working.
func TestOperatorTokenReachesTheNodesOwnListener(t *testing.T) {
	for name, trust := range map[string]func(t *testing.T, configPath string){
		"the CLI's own user": func(t *testing.T, _ string) {
			effectiveUID = os.Geteuid
		},
		"the data directory's owner": func(t *testing.T, configPath string) {
			cfg, err := loadConfigCLI(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(cfg.Node.DataDir, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a listed user": func(t *testing.T, _ string) {
			t.Setenv(trustedListenerUIDsEnv, fmt.Sprintf("7, %d", os.Geteuid()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, configPath, token := foreignListenerSetup(t)
			trust(t, configPath)
			cfg, err := loadConfigCLI(configPath)
			if err != nil {
				t.Fatal(err)
			}
			funnels := operatorFunnels(cfg)
			for _, call := range funnels {
				call()
			}
			_, credentials := s.seen()
			if len(credentials) != len(funnels) {
				t.Fatalf("%d of %d token-carrying calls reached the node's own listener", len(credentials), len(funnels))
			}
			for _, credential := range credentials {
				if credential != "Bearer "+token {
					t.Fatalf("credential=%q", credential)
				}
			}
		})
	}
}

// The wallet client dials the host the node was bound to, not always
// 127.0.0.1.
func TestWalletReachesANodeBoundToOneAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("binds 127.0.0.2, which only Linux routes to loopback")
	}
	s := newSquatter(t, "127.0.0.2:0")
	configPath, token, _ := walletTestConfig(t, s.server.URL)
	parsed, _ := url.Parse(s.server.URL)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = regexp.MustCompile(`(?m)^api_listen = .*$`).ReplaceAll(raw, []byte(fmt.Sprintf("api_listen = %q", "127.0.0.2:"+parsed.Port())))
	if err := os.WriteFile(configPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, _ := runWallet(t, "", "outputs", "--list", "-config", configPath)
	if strings.Contains(stderr, "not answering") {
		t.Fatalf("the node bound to 127.0.0.2 was not reached: %q", stderr)
	}
	if _, credentials := s.seen(); len(credentials) != 1 || credentials[0] != "Bearer "+token {
		t.Fatalf("credentials=%v", credentials)
	}
}

func TestLocalAPIOrigin(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:9333":   "http://127.0.0.1:9333",
		":9333":          "http://127.0.0.1:9333",
		"[::]:9333":      "http://127.0.0.1:9333",
		"9333":           "http://127.0.0.1:9333",
		"127.0.0.1:9333": "http://127.0.0.1:9333",
		"10.1.2.3:9333":  "http://10.1.2.3:9333",
		"[::1]:9334":     "http://[::1]:9334",
		"localhost:9333": "http://localhost:9333",
	} {
		if got := localAPIOrigin(listen); got != want {
			t.Errorf("localAPIOrigin(%q)=%q want %q", listen, got, want)
		}
	}
}

// The client for a node bound to one private or link-local address checks
// the listener too. A loopback listener stands in: the local transport dials
// loopback as well.
func TestOperatorLocalClientChecksTheListener(t *testing.T) {
	s, _, _ := foreignListenerSetup(t)
	request, err := http.NewRequest(http.MethodGet, s.server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	if _, err := operatorLocalHTTP(5 * time.Second).Do(request); listenerRefusal(err) != errForeignListener {
		t.Fatalf("err=%v, want the foreign listener refusal", err)
	}
	if requests, _ := s.seen(); requests != 0 {
		t.Fatalf("the foreign listener saw %d requests", requests)
	}
}

func TestOperatorClientForUsesTheLocalClientForANonLoopbackBase(t *testing.T) {
	if _, local := operatorClientFor("http://10.1.2.3:9333", time.Second).Transport.(*http.Transport); !local {
		t.Fatal("a node bound to a private address did not get the local client")
	}
	if _, local := operatorClientFor("http://127.0.0.1:9333", time.Second).Transport.(*http.Transport); local {
		t.Fatal("a loopback base got the local client")
	}
}

// The side-car admin call's TLS branch builds its own transport; it must
// check the listener as well.
func TestSidecarTLSPathChecksTheListener(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the listener owner is read from the Linux socket tables")
	}
	var seen atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(certPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	configPath, _, _ := walletTestConfig(t, server.URL)
	cfg, err := loadConfigCLI(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.API.TLSCert, cfg.API.TLSKey = certPath, certPath
	savedUID := effectiveUID
	effectiveUID = func() int { return 424242 }
	t.Setenv(trustedListenerUIDsEnv, "")
	t.Cleanup(func() { effectiveUID = savedUID; operatorNodeDataDir.Store(nil) })

	_, err = sidecarAdminCall(cfg, "GET", "/admin/sidecars", nil)
	if listenerRefusal(err) != errForeignListener || seen.Load() != 0 {
		t.Fatalf("err=%v requests=%d, want the foreign listener refusal and no request", err, seen.Load())
	}
	effectiveUID = os.Geteuid
	if _, err := sidecarAdminCall(cfg, "GET", "/admin/sidecars", nil); err != nil || seen.Load() != 1 {
		t.Fatalf("the node's own TLS listener was refused: err=%v requests=%d", err, seen.Load())
	}
}

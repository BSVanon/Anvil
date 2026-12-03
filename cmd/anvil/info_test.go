package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestInfoRedactsTokenUnlessShowSecrets(t *testing.T) {
	const token = "very-secret-operator-token-value"
	const wif = "KwDiBf89QgGbjEhKnhXJuH7LrciVrZi3qYjgd9M7rFU74sHUHy8S"
	sum := sha256.Sum256([]byte(token))
	fingerprint := hex.EncodeToString(sum[:])[:12]

	for _, jsonOut := range []bool{false, true} {
		var out bytes.Buffer
		writeInfo(&out, "identity", "address", token, jsonOut, false)
		got := out.String()
		if bytes.Contains([]byte(got), []byte(token)) || bytes.Contains([]byte(got), []byte(wif[:8])) {
			t.Fatalf("default info leaked a secret: %q", got)
		}
		if !bytes.Contains([]byte(got), []byte("<redacted> sha256:"+fingerprint)) {
			t.Fatalf("default info omitted fingerprint: %q", got)
		}
	}

	var shown bytes.Buffer
	writeInfo(&shown, "identity", "address", token, false, true)
	if !bytes.Contains(shown.Bytes(), []byte(token)) {
		t.Fatalf("--show-secrets output omitted token: %q", shown.String())
	}
}

func TestInfoPrintsNoneForEmptyToken(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		var out bytes.Buffer
		writeInfo(&out, "identity", "address", "", jsonOut, false)
		if !bytes.Contains(out.Bytes(), []byte("(none)")) {
			t.Fatalf("empty token output = %q, want (none)", out.String())
		}
	}
}

func TestInfoShowsTheAdminWithheldSnapshot(t *testing.T) {
	counters := &infoWithheldSends{EnvelopePush: 1, EnvelopePull: 2, SHIP: 3, Messagebox: 4, TxRelay: 5, PEX: 6, ACME: 7, GASPPublic: 8}
	var out bytes.Buffer
	writeInfoWithRuntime(&out, "identity", "address", "token", true, false, counters)
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if encoded, ok := got["withheld_sends"].(map[string]any); !ok || len(encoded) != 8 || encoded["gasp_public"] != float64(8) {
		t.Fatalf("CLI withheld_sends = %#v", got["withheld_sends"])
	}
}

func TestRuntimeWithheldSendsReadsAuthenticatedAdminSnapshot(t *testing.T) {
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/admin/node" || request.Header.Get("Authorization") != "Bearer token" {
			t.Fatalf("admin request = %s auth=%q", request.URL.Path, request.Header.Get("Authorization"))
		}
		body := `{"withheld_sends":{"envelope_push":1,"envelope_pull":2,"ship":3,"messagebox":4,"tx_relay":5,"pex":6,"acme":7,"gasp_public":8}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	cfg := &config.Config{Node: config.NodeConfig{APIListen: ":9333"}, API: config.APIConfig{AuthToken: "token"}}
	got := runtimeWithheldSends(cfg)
	if got == nil || got.TxRelay != 5 {
		t.Fatalf("runtime snapshot = %#v", got)
	}
}

func TestRuntimeWithheldSendsPreservesUint64Precision(t *testing.T) {
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = upgradeRoundTripFunc(func(*http.Request) (*http.Response, error) {
		body := `{"withheld_sends":{"envelope_push":9007199254740993,"envelope_pull":2,"ship":3,"messagebox":4,"tx_relay":5,"pex":6,"acme":7,"gasp_public":8}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	cfg := &config.Config{Node: config.NodeConfig{APIListen: ":9333"}, API: config.APIConfig{AuthToken: "token"}}
	counters := runtimeWithheldSends(cfg)
	var out bytes.Buffer
	writeInfoWithRuntime(&out, "identity", "address", "token", true, false, counters)
	if !strings.Contains(out.String(), `"envelope_push": 9007199254740993`) {
		t.Fatalf("CLI output lost uint64 precision: %s", out.String())
	}
}

func TestInfoRendersAuthenticatedAdminPeerSnapshot(t *testing.T) {
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/admin/node" || request.Header.Get("Authorization") != "Bearer token" {
			t.Fatalf("admin request = %s auth=%q", request.URL.Path, request.Header.Get("Authorization"))
		}
		body := `{"peers":[{"identity":"public","endpoint":"public.invalid"},{"identity":"private-class","endpoint":"private.invalid"},{"identity":"unlisted","endpoint":"unlisted.invalid","unlisted":true},{"identity":"closed-member","endpoint":"member.invalid"}],"recent_connections":[{"timestamp":"2026-01-02T03:04:05Z","event":"identified","identity":"closed-member"}],"withheld_sends":{}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	cfg := &config.Config{Node: config.NodeConfig{APIListen: ":9333"}, API: config.APIConfig{AuthToken: "token"}}
	runtime := runtimeNodeInfo(cfg)
	if runtime == nil || len(runtime.Peers) != 4 || len(runtime.RecentConnections) != 1 {
		t.Fatalf("authenticated admin snapshot = %#v", runtime)
	}
	for _, jsonOut := range []bool{false, true} {
		var out bytes.Buffer
		writeInfoWithRuntime(&out, "identity", "address", "token", jsonOut, false, runtime.WithheldSends, runtime)
		for _, identity := range []string{"public", "private-class", "unlisted", "closed-member"} {
			if !strings.Contains(out.String(), identity) {
				t.Errorf("json=%t CLI omitted admin peer %q: %s", jsonOut, identity, out.String())
			}
		}
		if !strings.Contains(out.String(), "recent_connections") && !strings.Contains(out.String(), "Recent connections:") {
			t.Errorf("json=%t CLI omitted recent connections: %s", jsonOut, out.String())
		}
	}
}

func TestLoadEnvFilePathDerivation(t *testing.T) {
	// Create a temp dir with a fake env file
	dir := t.TempDir()
	envContent := "TEST_ANVIL_KEY=test_value_123\n"
	envPath := filepath.Join(dir, "node-a.env")
	if err := os.WriteFile(envPath, []byte(envContent), 0600); err != nil {
		t.Fatal(err)
	}

	// Clear any existing value
	os.Unsetenv("TEST_ANVIL_KEY")

	// loadEnvFile should derive node-a.env from node-a.toml
	configPath := filepath.Join(dir, "node-a.toml")
	loadEnvFile(configPath)

	got := os.Getenv("TEST_ANVIL_KEY")
	if got != "test_value_123" {
		t.Fatalf("expected TEST_ANVIL_KEY=test_value_123, got %q", got)
	}

	// Clean up
	os.Unsetenv("TEST_ANVIL_KEY")
}

func TestLoadEnvFileNoTraversal(t *testing.T) {
	// Create a temp dir structure: parent/sub/node-a.toml
	// and parent/node-a.env (should NOT be loaded)
	parent := t.TempDir()
	sub := filepath.Join(parent, "sub")
	os.MkdirAll(sub, 0755)

	// Put env file in parent (traversal target)
	os.WriteFile(filepath.Join(parent, "node-a.env"), []byte("TRAVERSAL_KEY=bad\n"), 0600)

	// Put env file in sub (correct location)
	os.WriteFile(filepath.Join(sub, "node-a.env"), []byte("TRAVERSAL_KEY=good\n"), 0600)

	os.Unsetenv("TRAVERSAL_KEY")

	// Config path in sub — should load sub/node-a.env, not parent/node-a.env
	loadEnvFile(filepath.Join(sub, "node-a.toml"))

	got := os.Getenv("TRAVERSAL_KEY")
	if got != "good" {
		t.Fatalf("expected TRAVERSAL_KEY=good, got %q (traversal may have occurred)", got)
	}

	os.Unsetenv("TRAVERSAL_KEY")
}

func TestLoadEnvFileMissing(t *testing.T) {
	// loadEnvFile with nonexistent config should not panic
	loadEnvFile("/nonexistent/path/node-x.toml")
}

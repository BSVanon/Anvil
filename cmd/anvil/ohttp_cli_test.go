package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
)

func TestConfigSetAcceptsEveryOHTTPKey(t *testing.T) {
	path := configCLIBase(t, "")
	values := map[string]string{
		"ohttp.enabled":             "false",
		"ohttp.per_minute":          "17",
		"ohttp.max_request_bytes":   "2048",
		"ohttp.max_response_bytes":  "4096",
		"ohttp.max_in_flight":       "8",
		"ohttp.shared_limit_factor": "6",
		"ohttp.key_grace_minutes":   "5",
	}
	for key, value := range values {
		out := captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, key + "=" + value}) })
		if !strings.Contains(out, `"applies": "restart"`) {
			t.Fatalf("set %s output = %q", key, out)
		}
	}
	show := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	var entries []settings.Entry
	if err := json.Unmarshal([]byte(show), &entries); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Key, "ohttp.") && entry.Source == settings.SourceOverlay {
			seen[entry.Key] = strings.TrimSpace(strings.Trim(toText(entry.Value), `"`))
		}
	}
	for key, value := range values {
		if seen[key] != value {
			t.Errorf("%s = %q after set, want %q", key, seen[key], value)
		}
	}
}

func TestOHTTPCLIHasAdminAPIParity(t *testing.T) {
	const token = "ohttp-cli-token"
	root := t.TempDir()
	gateway, err := ohttpgateway.Open(filepath.Join(root, "keys"), ohttpgateway.Options{
		Grace: time.Hour, PerMinute: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(api.ServerConfig{AuthToken: token})
	t.Cleanup(srv.Close)
	srv.SetOHTTP(gateway, 2<<20, 1<<20, 64, 10)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	configPath := filepath.Join(root, "node.toml")
	configText := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" +
		strings.TrimPrefix(ts.URL, "http://") + "\"\n[api]\nauth_token = \"" + token + "\"\n"
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}

	status, asJSON, err := runOHTTP([]string{"status", "-json", "-config", configPath})
	if err != nil || !asJSON {
		t.Fatalf("ohttp status = %v, json=%v", err, asJSON)
	}
	if route := adminRouteValue(t, srv, token, "/admin/ohttp"); !reflect.DeepEqual(route, status) {
		t.Fatalf("status route != CLI\nroute: %#v\nCLI: %#v", route, status)
	}
	rotated, _, err := runOHTTP([]string{"rotate", "-config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	if route := adminRouteValue(t, srv, token, "/admin/ohttp"); !reflect.DeepEqual(route, rotated) {
		t.Fatalf("rotate route != CLI\nroute: %#v\nCLI: %#v", route, rotated)
	}
	encoded, _ := json.Marshal(rotated)
	if strings.Contains(string(encoded), "seed") || strings.Contains(string(encoded), "private") {
		t.Fatalf("operator response exposed private key material: %s", encoded)
	}
}

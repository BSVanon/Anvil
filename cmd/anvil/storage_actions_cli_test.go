package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestStorageActionCLIParity(t *testing.T) {
	const token = "storage-actions-token"
	hash := strings.Repeat("ab", 32)
	type observedRequest struct {
		method, path string
		body         map[string]any
	}
	requests := make(chan observedRequest, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		requests <- observedRequest{method: r.Method, path: r.URL.Path, body: body}
		answer := map[string]any{"status": "success"}
		switch r.URL.Path {
		case "/admin/storage/delete":
			answer["objectID"] = "3MNQE1X"
		case "/admin/storage/blocklist":
			if r.Method == http.MethodGet {
				answer["hashes"] = []string{hash}
			} else {
				answer["sha256"], answer["deleted"] = hash, 1
			}
		case "/admin/storage/pull":
			answer["uhrpUrl"], answer["size"] = "uhrp://example", 12
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(server.Close)
	root := t.TempDir()
	configPath := filepath.Join(root, "anvil.toml")
	configBody := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(server.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		args         []string
		method, path string
		body         map[string]any
	}{
		{[]string{"delete", "3MNQE1X", "--config", configPath}, http.MethodPost, "/admin/storage/delete", map[string]any{"target": "3MNQE1X"}},
		{[]string{"block", hash, "--delete", "--config", configPath}, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": hash, "delete": true}},
		{[]string{"unblock", hash, "--config", configPath}, http.MethodDelete, "/admin/storage/blocklist/" + hash, nil},
		{[]string{"blocklist", "--config", configPath}, http.MethodGet, "/admin/storage/blocklist", nil},
		{[]string{"pull", "https://public.example/file", "--sha256", hash, "--retention", "90", "--config", configPath}, http.MethodPost, "/admin/storage/pull", map[string]any{
			"sourceURL": "https://public.example/file", "sha256": hash, "retentionPeriod": float64(90),
		}},
	}
	for _, tc := range tests {
		if _, _, err := runStorage(tc.args); err != nil {
			t.Fatalf("runStorage(%v): %v", tc.args, err)
		}
		got := <-requests
		if got.method != tc.method || got.path != tc.path {
			t.Fatalf("runStorage(%v) called %s %s", tc.args, got.method, got.path)
		}
		if !reflect.DeepEqual(got.body, tc.body) {
			t.Fatalf("runStorage(%v) body = %#v, want %#v", tc.args, got.body, tc.body)
		}
	}
}

func TestStorageActionCLIRequiresExactArguments(t *testing.T) {
	for _, args := range [][]string{
		{"delete"}, {"block"}, {"unblock"}, {"blocklist", "extra"},
		{"pull", "https://public.example/file", "--retention", "60"},
		{"pull", "https://public.example/file", "--sha256", strings.Repeat("0", 64)},
		{"unblock", strings.Repeat("0", 64), "--delete"},
	} {
		if _, _, err := runStorage(args); err == nil || !strings.Contains(err.Error(), "usage: anvil storage") {
			t.Fatalf("runStorage(%v) = %v, want usage", args, err)
		}
	}
}

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// `anvil brc105 recovery list|delete` call the operator routes with the
// operator token and print what they answer; a refusal reaches the operator
// with its code, and the text view names ids and transactions only.
func TestBRC105CLICallsTheRecoveryRoutes(t *testing.T) {
	const token = "brc105-cli-operator-token"
	id := strings.Repeat("ab", 32) + "-" + strings.Repeat("0", 16)
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/brc105/recovery":
			_, _ = w.Write([]byte(`{"records":[{"id":"` + id + `","txid":"` + strings.Repeat("ab", 32) + `","outputIndex":2,"live":false,"readable":true}],"total":1}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/brc105/recovery/"+id:
			_, _ = w.Write([]byte(`{"id":"` + id + `","deleted":true}`))
		default:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"ERR_BRC105_RECOVERY_LIVE","error":"a running payment owns this record"}`))
		}
	}))
	t.Cleanup(ts.Close)
	root := t.TempDir()
	configPath := filepath.Join(root, "anvil.toml")
	body := "[node]\ndata_dir = \"" + filepath.Join(root, "data") + "\"\napi_listen = \"" + strings.TrimPrefix(ts.URL, "http://") + "\"\n" +
		"[api]\nauth_token = \"" + token + "\"\n[bsv]\nnodes = []\n[arc]\nenabled = false\n"
	if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	list, asJSON, err := runBRC105([]string{"recovery", "list", "-json", "-config", configPath})
	if err != nil || !asJSON || list["total"] != float64(1) {
		t.Fatalf("list = %v json=%v err=%v", list, asJSON, err)
	}
	var text bytes.Buffer
	printBRC105Result(&text, list)
	assertContainsAll(t, "list text", text.String(), []string{id, strings.Repeat("ab", 32), "waiting", "1 records"})
	deleted, _, err := runBRC105([]string{"recovery", "delete", id, "-config", configPath})
	if err != nil || !reflect.DeepEqual(deleted, map[string]any{"id": id, "deleted": true}) {
		t.Fatalf("delete = %v err=%v", deleted, err)
	}
	if want := []string{"GET /admin/brc105/recovery", "DELETE /admin/brc105/recovery/" + id}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("routes called = %v, want %v", calls, want)
	}
	if _, _, err := runBRC105([]string{"recovery", "delete", "x" + id, "-config", configPath}); err == nil || !strings.Contains(err.Error(), "ERR_BRC105_RECOVERY_LIVE") {
		t.Fatalf("a refused delete = %v, want the node's code", err)
	}
	for _, bad := range [][]string{nil, {"recovery"}, {"recovery", "delete"}, {"recovery", "bogus"}, {"other", "list"}} {
		if _, _, err := runBRC105(bad); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("args %v = %v, want usage", bad, err)
		}
	}
}

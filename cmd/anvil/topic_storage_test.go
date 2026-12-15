package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestTopicStorageSuffix(t *testing.T) {
	storage := []interface{}{
		map[string]interface{}{"topic": "tm_uncounted", "counted": false, "index_quota_refusals": float64(2), "stored_bytes_refusals": float64(4)},
		map[string]interface{}{"topic": "tm_counted", "counted": true, "outputs": float64(3), "bytes": float64(99), "quota_bytes": float64(1000), "index_quota_refusals": float64(6), "stored_bytes_refusals": float64(8)},
	}
	for _, test := range []struct {
		manager string
		want    string
	}{
		{manager: "tm_missing", want: ""},
		{manager: "tm_uncounted", want: " storage=not-counted index_quota_refusals=2 stored_bytes_refusals=4"},
		{manager: "tm_counted", want: " outputs=3 bytes=99 quota=1000 index_quota_refusals=6 stored_bytes_refusals=8"},
	} {
		if got := topicStorageSuffix(storage, test.manager); got != test.want {
			t.Fatalf("topicStorageSuffix(%q)=%q, want %q", test.manager, got, test.want)
		}
	}
}

func TestTopicStorageFromNode(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	authorization := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/topics", func(w http.ResponseWriter, r *http.Request) {
		authorization <- r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"storage": []interface{}{map[string]interface{}{"topic": "tm_alpha", "counted": true}},
		})
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	cfg := &config.Config{}
	cfg.Node.APIListen = listener.Addr().String()
	cfg.API.AuthToken = "secret"
	storage := topicStorageFromNode(cfg)
	if len(storage) != 1 {
		t.Fatalf("storage=%#v", storage)
	}
	if got := <-authorization; got != "Bearer secret" {
		t.Fatalf("authorization=%q", got)
	}
	item, _ := storage[0].(map[string]interface{})
	if item["topic"] != "tm_alpha" || item["counted"] != true {
		t.Fatalf("storage item=%#v", item)
	}
}

func TestDeclaredQuotaFallbackDistinguishesNoTopicsFromOfflineState(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	if got := declaredQuotaFallback(cfg); got.Status != doctor.StatusSkipped || got.Code != doctor.CodeNotConfigured {
		t.Fatalf("no topics fallback=%+v", got)
	}
	topicDir := filepath.Join(cfg.Node.DataDir, "topics")
	if err := os.MkdirAll(topicDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicDir, "tm_neutral.json"), []byte(acceptanceDeclaration("51")), 0o640); err != nil {
		t.Fatal(err)
	}
	if got := declaredQuotaFallback(cfg); got.Status != doctor.StatusSkipped || got.Code != doctor.CodeUnavailable {
		t.Fatalf("offline topic fallback=%+v", got)
	}
}

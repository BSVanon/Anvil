package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/stretchr/testify/require"
)

func TestWireSidecarsStartsForwardingAfterOperatorCreatesRegistry(t *testing.T) {
	dir := t.TempDir()
	rt := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dir}}}
	srv := api.NewServer(api.ServerConfig{})
	t.Cleanup(srv.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		io.WriteString(w, "sidecar response")
	}))
	t.Cleanup(upstream.Close)
	rt.wireSidecars(srv)
	t.Cleanup(rt.close)

	handler := srv.Handler()
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/svc/x/resource", nil))
		return w
	}
	if got := request().Code; got != http.StatusNotFound {
		t.Fatalf("empty registry status = %d", got)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("empty registry created files: %v %v", files, err)
	}
	registry := fmt.Sprintf(`[{"name":"x","upstream":%q,"auth":"none"}]`, upstream.URL)
	if err := os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	require.Eventually(t, func() bool {
		w := request()
		return w.Code == http.StatusOK && w.Body.String() == "sidecar response"
	}, 5*time.Second, 20*time.Millisecond)
}

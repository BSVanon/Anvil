package content

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScopedFetchFailuresMatchRefusedContent(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	txid := strings.Repeat("a", 64)
	outpoint := txid + "_0"
	blockHash := strings.Repeat("b", 64)
	const blockError = "upstream block read timed out"
	const client = "192.0.2.20:12345"
	for _, tc := range []struct {
		name, method, path, allBody, logMessage string
		blockFallback                           bool
	}{
		{"transaction", http.MethodGet, "/content/" + outpoint, "fetch failed", "content transaction fetch failed", false},
		{"transaction via block", http.MethodGet, "/content/" + outpoint, "fetch failed", "content transaction fetch failed", true},
		{"block bootstrap", http.MethodPost, "/bootstrap/block/" + blockHash, "block fetch failed", "content block fetch failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			node := newGateNode(t)
			blocks := &failedFetchBlocks{err: errors.New(blockError)}
			node.s.blockSource = blocks
			if tc.blockFallback {
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/tx/"+txid+"/status" {
						io.WriteString(w, `{"block_hash":"`+blockHash+`"}`)
						return
					}
					http.NotFound(w, r)
				}))
				t.Cleanup(provider.Close)
				node.s.wocURL = provider.URL
			}
			node.mux.HandleFunc("POST /bootstrap/block/{blockHash}", node.s.BootstrapBlock)
			do := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(tc.method, tc.path, nil)
				req.RemoteAddr = client
				rec := httptest.NewRecorder()
				node.mux.ServeHTTP(rec, req)
				return rec
			}
			all := httptest.NewRecorder()
			http.Error(all, tc.allBody, http.StatusBadGateway)
			sameReply(t, "all mode", do(), all)

			logs.Reset()
			node.s.SetServePolicy(ServeScoped, &gateIndex{outpoints: map[string]bool{outpoint: true}})
			refused := node.get("/content/" + blockHash + "_0")
			if refused.Code != http.StatusNotFound || refused.Body.String() != "content not found\n" {
				t.Fatalf("refused = %d %q", refused.Code, refused.Body.String())
			}
			sameReply(t, "scoped fetch failure", do(), refused)
			if (tc.blockFallback || tc.method == http.MethodPost) && blocks.calls != 2 {
				t.Errorf("block fetch attempts = %d, want one per serving mode", blocks.calls)
			}
			if count := node.s.ServeStatus()["refused"]; count != int64(2) {
				t.Errorf("doctor's refused counter = %v, want 2", count)
			}
			if got := logs.String(); !strings.Contains(got, tc.logMessage) || !strings.Contains(got, "error_class=other") {
				t.Errorf("operator log = %q, want %q with a fixed error class", got, tc.logMessage)
			}
			for _, private := range []string{client, txid, blockHash, blockError} {
				if strings.Contains(logs.String(), private) {
					t.Errorf("operator log contains %q", private)
				}
			}
		})
	}
}

type failedFetchBlocks struct {
	err   error
	calls int
}

func (b *failedFetchBlocks) LookupCachedTx(string) (string, bool) { return "", false }

func (b *failedFetchBlocks) FetchTxFromBlock(string, string) (string, error) {
	b.calls++
	return "", b.err
}

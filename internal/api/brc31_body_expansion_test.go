package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

type brc31MeasureTransport struct {
	handler  http.Handler
	baseline *runtime.MemStats
	peak     *runtime.MemStats
}

type brc31MeasureWriter struct {
	*httptest.ResponseRecorder
	peak    *runtime.MemStats
	sampled bool
}

func (w *brc31MeasureWriter) WriteHeader(status int) {
	if !w.sampled {
		runtime.ReadMemStats(w.peak)
		w.sampled = true
	}
	w.ResponseRecorder.WriteHeader(status)
}

func (w *brc31MeasureWriter) Write(body []byte) (int, error) {
	if !w.sampled {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseRecorder.Write(body)
}

func (t brc31MeasureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	if request.Method == http.MethodPut && strings.HasPrefix(request.URL.Path, "/admin/tx/") {
		runtime.GC()
		runtime.ReadMemStats(t.baseline)
	}
	recorder := &brc31MeasureWriter{ResponseRecorder: httptest.NewRecorder(), peak: t.peak}
	t.handler.ServeHTTP(recorder, request)
	response := recorder.ResponseRecorder.Result()
	response.Request = request
	return response, nil
}

// TestBRC31BodyExpansionMeasurement measures heap in use after an honest BRC-31
// transaction request has passed through the bounding wrapper, the real auth
// middleware and the body-reading handler. brc31BodyExpansion is its rounded-up
// multiplier.
func TestBRC31BodyExpansionMeasurement(t *testing.T) {
	const bodySize = 8 << 20
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := os.Mkdir(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		TxFolder: txsource.NewFolderSource(folder, bodySize, nil),
		Admin: AdminConfig{
			OperatorKeys: []string{operatorHex},
			TxFolder:     folder, DataDir: dataDir, TxFolderMaxBytes: bodySize,
		},
	})

	var baseline, peak runtime.MemStats
	client := authhttp.New(operatorWallet, authhttp.WithHttpClientTransport(brc31MeasureTransport{
		handler: srv.Handler(), baseline: &baseline, peak: &peak,
	}))
	payload := transactionOfSize(t, bodySize)
	status, body := fetchBRC31Raw(t, client, http.MethodPut, "/admin/tx/"+txsource.TxID(payload), payload)
	if status != http.StatusOK || !containsTxStatus(t, []byte(body), txsource.StatusWritten) {
		t.Fatalf("calibration PUT = %d %s", status, body)
	}
	runtime.KeepAlive(payload)

	if peak.HeapInuse < baseline.HeapInuse {
		t.Fatalf("heap-in-use fell during calibration: before=%d after=%d", baseline.HeapInuse, peak.HeapInuse)
	}
	delta := int64(peak.HeapInuse - baseline.HeapInuse)
	measured := (delta + bodySize - 1) / bodySize
	t.Logf("BRC-31 body heap-in-use delta: %d bytes for %d bytes (rounded multiplier %d)", delta, bodySize, measured)
	if delta <= 2*bodySize {
		t.Fatalf("measurement did not retain the expected body copies: delta=%d", delta)
	}
	if measured > brc31BodyExpansion {
		t.Fatalf("measured multiplier %d exceeds reserved multiplier %d", measured, brc31BodyExpansion)
	}
}

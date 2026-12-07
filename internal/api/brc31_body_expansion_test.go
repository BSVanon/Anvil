package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
)

// brc31BodyExpansionChild marks the fresh process that takes the measurement.
const brc31BodyExpansionChild = "ANVIL_BRC31_BODY_EXPANSION_CHILD"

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
// multiplier. Stray allocation elsewhere in the process can only add to a
// sample, so the smallest of up to three samples is the measurement; the
// copies themselves are deterministic.
//
// The measurement is process-wide heap, so the test runs it in a fresh
// process of this test binary where nothing else allocates: tests running
// beside it in the whole suite add to the heap and made a correct multiplier
// read one too high.
func TestBRC31BodyExpansionMeasurement(t *testing.T) {
	if os.Getenv(brc31BodyExpansionChild) != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestBRC31BodyExpansionMeasurement$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), brc31BodyExpansionChild+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("fresh process output:\n%s", out)
		if err != nil {
			t.Fatalf("measurement in a fresh process failed: %v", err)
		}
		return
	}
	const bodySize = 8 << 20
	const samples = 3
	payload := transactionOfSize(t, bodySize)
	var delta int64
	for i := 0; i < samples; i++ {
		sample := measureBRC31BodyHeap(t, payload, bodySize)
		if i == 0 || sample < delta {
			delta = sample
		}
		if (delta+bodySize-1)/bodySize <= brc31BodyExpansion {
			break
		}
	}
	runtime.KeepAlive(payload)
	measured := (delta + bodySize - 1) / bodySize
	t.Logf("BRC-31 body heap-in-use delta: %d bytes for %d bytes (rounded multiplier %d)", delta, bodySize, measured)
	if delta <= 2*bodySize {
		t.Fatalf("measurement did not retain the expected body copies: delta=%d", delta)
	}
	if measured > brc31BodyExpansion {
		t.Fatalf("measured multiplier %d exceeds reserved multiplier %d", measured, brc31BodyExpansion)
	}
}

// measureBRC31BodyHeap sends one authenticated PUT of payload through a fresh
// server and returns the heap-in-use growth seen when the handler answers.
func measureBRC31BodyHeap(t *testing.T, payload []byte, bodySize int64) int64 {
	t.Helper()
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
	t.Cleanup(srv.Close)

	var baseline, peak runtime.MemStats
	client := authhttp.New(operatorWallet, authhttp.WithHttpClientTransport(brc31MeasureTransport{
		handler: srv.Handler(), baseline: &baseline, peak: &peak,
	}))
	status, body := fetchBRC31Raw(t, client, http.MethodPut, "/admin/tx/"+txsource.TxID(payload), payload)
	if status != http.StatusOK || !containsTxStatus(t, []byte(body), txsource.StatusWritten) {
		t.Fatalf("calibration PUT = %d %s", status, body)
	}
	if peak.HeapInuse < baseline.HeapInuse {
		t.Fatalf("heap-in-use fell during calibration: before=%d after=%d", baseline.HeapInuse, peak.HeapInuse)
	}
	return int64(peak.HeapInuse - baseline.HeapInuse)
}

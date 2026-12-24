package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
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

// brc31LivePeak samples the heap in use right after each forced collection
// while the handler runs, so every sample holds the copies the request keeps
// live at that moment and no garbage. The collector is otherwise off in the
// measuring process (see the test), so nothing frees a copy between samples
// but the sampler itself. The highest sample is kept in peak.
func brc31LivePeak(peak *runtime.MemStats) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.GC()
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.HeapInuse {
				*peak = m
			}
			select {
			case <-quit:
				return
			default:
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

func (t brc31MeasureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request.RequestURI = request.URL.RequestURI()
	request.RemoteAddr = "127.0.0.1:1"
	measured := request.Method == http.MethodPut && strings.HasPrefix(request.URL.Path, "/admin/tx/")
	if measured {
		runtime.GC()
		runtime.ReadMemStats(t.baseline)
		defer brc31LivePeak(t.peak)()
	}
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// TestBRC31BodyExpansionMeasurement measures the heap the body copies of an
// honest BRC-31 transaction request keep live while it passes through the
// bounding wrapper, the real auth middleware and the body-reading handler.
// brc31BodyExpansion is its rounded-up multiplier.
//
// Heap in use read at one instant also counts garbage the collector has not
// freed yet, and how much that is follows how much CPU the collector got: the
// same 8 MiB body read 7.05x idle and 9x on a loaded host, and with the
// collector off every copy ever made reads 9.1x. So the collector is off in
// the measuring process and a sampler forces one after another while the
// handler runs, reading the heap in use right after each; the highest sample is
// the copies the request holds live at its widest, 6.0x. A single reading can
// be off either way, though (a sampler that misses the widest instant read
// 5.0x, and one reading in about eight read 9.1x, as if nothing had been
// freed), and a host under load pushed the median of five to 7.04x against a
// 6.5x bound. Load only adds to a reading (garbage the collector had not freed,
// a copy the sampler caught twice), so the measurement is taken from the low
// end: the second smallest of seven readings. One low reading (the sampler that
// missed the widest instant) cannot drive it below what the request holds, as
// it would the smallest; it takes two, while load has to lift six of the seven
// to fail a correct request.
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
	debug.SetGCPercent(-1)
	const bodySize = 8 << 20
	const samples = 7
	// The live copies measure 5.99x. One body copy more is 7x, which the 8x
	// reservation still covers, so the reservation alone would not notice a
	// handler that holds one more copy; this bound, half a body above the
	// measurement, does. A change that adds a copy on purpose raises it here
	// together with the reservation it then needs.
	const liveBound = bodySize*6 + bodySize/2
	payload := transactionOfSize(t, bodySize)
	readings := make([]int64, samples)
	for i := range readings {
		readings[i] = measureBRC31BodyHeap(t, payload, bodySize)
	}
	sort.Slice(readings, func(i, j int) bool { return readings[i] < readings[j] })
	delta := readings[1] // the second smallest: one under-reading cannot lower it
	t.Logf("readings: %v", readings)
	runtime.KeepAlive(payload)
	measured := (delta + bodySize - 1) / bodySize
	t.Logf("BRC-31 body heap-in-use delta: %d bytes for %d bytes (rounded multiplier %d)", delta, bodySize, measured)
	if delta <= 2*bodySize {
		t.Fatalf("measurement did not retain the expected body copies: delta=%d", delta)
	}
	if measured > brc31BodyExpansion {
		t.Fatalf("measured multiplier %d exceeds reserved multiplier %d", measured, brc31BodyExpansion)
	}
	if delta > liveBound {
		t.Fatalf("live body copies hold %d bytes, %.2fx the body, over the %.1fx they held when calibrated: a request path now holds another copy", delta, float64(delta)/bodySize, float64(liveBound)/bodySize)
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

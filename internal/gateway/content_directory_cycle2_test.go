package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
)

type blockingDirectoryGraph struct {
	*directoryGraph
	mapOut  string
	started chan struct{}
	release chan struct{}
}

func (g *blockingDirectoryGraph) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	if txid+"_"+strconv.Itoa(vout) != g.mapOut {
		return g.directoryGraph.Inscription(ctx, txid, vout)
	}
	select {
	case <-g.started:
	default:
		close(g.started)
	}
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case <-g.release:
		return g.directoryGraph.Inscription(ctx, txid, vout)
	}
}

type trackingResponse struct {
	header http.Header
	code   int
	body   strings.Builder
}

func newTrackingResponse() *trackingResponse     { return &trackingResponse{header: make(http.Header)} }
func (w *trackingResponse) Header() http.Header  { return w.header }
func (w *trackingResponse) WriteHeader(code int) { w.code = code }
func (w *trackingResponse) Write(body []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(body)
}

func TestContentDirectoryCancelledWaiterDoesNotCancelJoinedResponse(t *testing.T) {
	f := newDirectoryFixture()
	blocking := &blockingDirectoryGraph{
		directoryGraph: f.graph, mapOut: f.mapOut,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	handler := newContentDirectory(blocking)
	attached := make(chan struct{})
	handler.SetLoadHooksForTest(func() { attached <- struct{}{} }, nil)
	mux := http.NewServeMux()
	mux.Handle("GET /content/{origin}/{path...}", handler)

	ctx, cancel := context.WithCancel(context.Background())
	firstRequest := httptest.NewRequest(http.MethodGet, "/content/"+f.mapOut+"/", nil).WithContext(ctx)
	first := newTrackingResponse()
	firstDone := make(chan struct{})
	go func() {
		mux.ServeHTTP(first, firstRequest)
		close(firstDone)
	}()
	<-blocking.started
	<-attached

	second := httptest.NewRecorder()
	secondDone := make(chan struct{})
	go func() {
		mux.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/content/"+f.mapOut+"/", nil))
		close(secondDone)
	}()
	<-attached
	cancel()
	<-firstDone
	if first.code != 0 || first.body.Len() != 0 || first.header.Get("Cache-Control") != "" {
		t.Fatalf("cancelled waiter wrote code=%d headers=%v body=%q", first.code, first.header, first.body.String())
	}
	close(blocking.release)
	<-secondDone
	if second.Code != http.StatusOK || second.Body.String() != "home" ||
		second.Header().Get("Cache-Control") != content.ImmutableCacheControl ||
		second.Header().Get(siteMapHeader) != f.mapOut || second.Header().Get(outpointHeader) != f.index {
		t.Fatalf("joined response = %d %v %q", second.Code, second.Header(), second.Body.String())
	}
}

func TestORDFSFixtureSharedDecodedPathOutpointIsOneScopeRoot(t *testing.T) {
	const (
		fixture = "testdata/ordfs/015dcd69d0d6bda5a6c3013fe5749acc27adb34de07eb9dee6253fde2c74d842_0.json"
		shared  = "352eec837a85aae841ac91fee0e45ad1132c0d910c561c5e48e08e5f94e87288_0"
	)
	body, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var paths map[string]string
	if err := json.Unmarshal(body, &paths); err != nil {
		t.Fatal(err)
	}
	want := "ord://" + shared
	if paths["über uns/index.html"] != want || paths["%C3%BCber%20uns/index.html"] != want {
		t.Fatalf("fixture twins = %q and %q, want %q", paths["über uns/index.html"], paths["%C3%BCber%20uns/index.html"], want)
	}
	counts := map[string]int{}
	for _, outpoint := range SiteMapRootExpander(siteMapContentType, body) {
		counts[outpoint]++
	}
	if counts[shared] != 1 {
		t.Fatalf("shared fixture outpoint counted %d times, want once", counts[shared])
	}
}

func TestSiteContentStrictParserGolden(t *testing.T) {
	f := newSiteMapFixture()
	handler := f.handler(t, "domain site.example.org")
	txid := strings.TrimSuffix(f.origin, "_0")
	for _, tc := range []struct {
		name, path, body string
	}{
		{"signed seq query", "/content/" + f.origin + "?seq=+1", "invalid seq: want -1 or a version number\n"},
		{"negative zero seq query", "/content/" + f.origin + "?seq=-0", "invalid seq: want -1 or a version number\n"},
		{"signed path seq", "/content/" + f.origin + ":+1", "invalid seq: want -1 or a version number\n"},
		{"vout above uint32", "/content/" + txid + "_4294967296", "invalid txid\n"},
		{"query seq above uint32", "/content/" + f.origin + "?seq=4294967296", "invalid seq: want -1 or a version number\n"},
		{"path seq above uint32", "/content/" + f.origin + ":4294967296", "invalid seq: want -1 or a version number\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := requestSite(handler, tc.path, nil)
			if got.Code != http.StatusBadRequest || got.Body.String() != tc.body {
				t.Fatalf("%s = %d %v %q", tc.path, got.Code, got.Header(), got.Body.String())
			}
		})
	}
}

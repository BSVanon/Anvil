package gateway

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakContent struct {
	*graphContent
	s      testlog.Sentinels
	failed atomic.Int32
	fail   bool
}

func (f *logLeakContent) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	if f.fail && txid == f.s.TxID {
		f.failed.Add(1)
		return nil, "", fmt.Errorf("fetch https://provider.example.org/%s", f.s.Upstream)
	}
	return f.graphContent.Inscription(ctx, txid, vout)
}

type logLeakDirectoryScope struct{ outpoint string }

func (s logLeakDirectoryScope) Has(op string) bool          { return s.outpoint == op }
func (s logLeakDirectoryScope) HasOrigin(op string) bool    { return s.Has(op) }
func (s logLeakDirectoryScope) Status() content.IndexStatus { return content.IndexStatus{Warm: true} }

type logLeakGatewayRow struct {
	class   testlog.RouteClass
	success string
	failure string
	extras  []string
	probe   func(*testing.T)
}

// Router and SiteHandler dispatch directly. The dispatch inventory in
// internal/api/sidecar_scope_inventory_test.go checks their branches.
var logLeakGatewayRoutes = map[string]logLeakGatewayRow{
	"site root":    {testlog.Upstream, "map", "tracked root", []string{"non-map", "map member"}, nil},
	"site content": {testlog.Upstream, "direct content", "request locator", nil, nil},
	"site path":    {testlog.Upstream, "mapped path", "mapped path error", nil, nil},
	"mesh upgrade": {class: testlog.Upstream, probe: logLeakMeshUpgrade},
}

func TestLogLeakGT13GR6GatewayRouteClasses(t *testing.T) {
	// These branches are pinned against the router and site handler by
	// TestSidecarGatewayDispatchInventory.
	patterns := slices.Sorted(maps.Keys(logLeakGatewayRoutes))
	require.Equal(t, []string{"mesh upgrade", "site content", "site path", "site root"}, patterns)
	counts := make(map[testlog.RouteClass]int)
	for _, pattern := range patterns {
		row := logLeakGatewayRoutes[pattern]
		counts[row.class]++
		if err := testlog.CheckRouteClass(pattern, row.class, "", row.probe != nil || (row.success != "" && row.failure != "")); err != nil {
			t.Error(err)
		}
	}
	t.Logf("Gateway: %d no_input, %d local, %d upstream", counts[testlog.NoInput], counts[testlog.Local], counts[testlog.Upstream])
}

func TestLogLeakGT11GR1GR5GatewayTraffic(t *testing.T) {
	for pattern, route := range logLeakGatewayRoutes {
		if route.probe != nil {
			t.Run(pattern, route.probe)
		}
		if route.success != "" {
			for _, name := range append([]string{route.success, route.failure}, route.extras...) {
				t.Run(name, func(t *testing.T) { logLeakGatewayCase(t, name) })
			}
		}
	}
	t.Run("directory", func(t *testing.T) { logLeakGatewayCase(t, "directory") })
}

func logLeakGatewayCase(t *testing.T, name string) {
	t.Helper()

	s := testlog.For("GT-11/" + name)
	capture := testlog.Start(t)
	f := newSiteMapFixture()
	g := &logLeakContent{graphContent: f.g, s: s, fail: true}
	policy, _, _ := newTestPolicy(t, "domain site.example.org\n", &fakeTXTLookup{records: []string{"ordfs=" + f.origin}})
	host, path, want, status := "site.example.org", "/", "<h1>home</h1>", http.StatusOK
	var upstream atomic.Int32
	var known []testlog.Known
	outpoint := s.TxID + "_0"
	switch name {
	case "non-map":
		f.v.versions[f.origin] = []string{f.origin}
		want = "old root"
	case "direct content":
		path, want = "/content/"+outpoint, "direct content"
		f.g.set(outpoint, want)
		g.fail = false
	case "mapped path":
		path, want = "/"+s.Path, "mapped content"
		f.g.set(f.mapOut, string(siteMapJSON(siteMapPair(s.Path, f.about))))
		f.g.set(f.about, want)
	case "request locator":
		path, want, status = "/content/"+outpoint, "fetch failed\n", http.StatusBadGateway
	case "map member":
		f.g.set(f.mapOut, string(siteMapJSON(siteMapPair("index.html", outpoint))))
		want, status = "fetch failed\n", http.StatusBadGateway
	case "mapped path error":
		// Use a non-root request for the route's failure variant.
		path = "/" + s.Path
		f.g.set(f.mapOut, string(siteMapJSON(siteMapPair(s.Path, outpoint))))
		want, status = "fetch failed\n", http.StatusBadGateway
	case "tracked root":
		f.v.versions[f.origin] = []string{f.origin, outpoint}
		want, status = "fetch failed\n", http.StatusBadGateway
		known = append(known, testlog.Known{
			Finding: testlog.Finding{Surface: "header Etag", Kind: "underscore outpoint"},
			Detail:  "tracked outpoint in the failed response ETag", Owner: "G2a",
		})
	case "directory":
		host, path, want, status = "api.example.org", "/content/"+outpoint+"/", "content not found\n", http.StatusNotFound
	}
	switch name {
	case "request locator", "map member", "mapped path error", "tracked root":
		known = append(known, testlog.Known{
			Finding: testlog.Finding{Surface: "log", Kind: "txid"},
			Detail:  "gateway content fetch failure", Owner: "G2a",
		})
	case "directory":
		known = append(known, testlog.Known{
			Finding: testlog.Finding{Surface: "log", Kind: "underscore outpoint"},
			Detail:  "scoped directory map fetch failure", Owner: "G2a",
		})
	}
	netguard.SetRoundTripperForTest(t, testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		upstream.Add(1)
		return &http.Response{
			StatusCode: http.StatusBadGateway, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(s.Upstream)),
		}, nil
	}))
	directory := content.NewServer("https://provider.example.org", nil, nil, nil)
	directory.SetServePolicy(content.ServeScoped, logLeakDirectoryScope{outpoint})
	api := http.NewServeMux()
	api.Handle("GET /content/{origin}/{path...}", NewContentDirectory(directory))
	router := &Router{APIHost: "api.example.org", API: api, Sites: NewSiteHandler(SiteHandlerConfig{
		Policy: policy, Content: g, Versions: f.v, ContentScope: "any",
	})}
	ts := httptest.NewUnstartedServer(router)
	ts.Config.ErrorLog = capture.ErrorLog()
	ts.Start()
	defer ts.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path+"?probe="+s.Query, nil)
	require.NoError(t, err)
	req.Host = host
	req.Header.Set("Referer", "https://client.example/"+s.Referer)
	res, err := ts.Client().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	ts.Close()
	require.Equal(t, status, res.StatusCode)
	require.Equal(t, want, string(body))
	switch name {
	case "map":
		require.Positive(t, f.g.calls[f.index])
	case "non-map":
		require.Positive(t, f.g.calls[f.origin])
	case "direct content":
		require.Positive(t, f.g.calls[outpoint])
		require.Equal(t, []string{outpoint}, res.Header.Values(outpointHeader))
		res.Header.Del(outpointHeader)
	case "mapped path":
		require.Positive(t, f.g.calls[f.about])
	case "directory":
		require.Positive(t, upstream.Load())
		require.Equal(t, "text/plain; charset=utf-8", res.Header.Get("Content-Type"))
		require.Equal(t, "nosniff", res.Header.Get("X-Content-Type-Options"))
		require.Empty(t, res.Header.Get("Location"))
		require.Empty(t, res.Header.Get(outpointHeader))
		require.Empty(t, res.Header.Get(siteMapHeader))
	default:
		require.Positive(t, g.failed.Load())
	}
	testlog.RequireResponseJSON(t, res.StatusCode, res.Header, body)
	found := append(s.InOutput(capture.Finish()), s.InHeaders(res.Header)...)
	testlog.Check(t, append(found, s.Find("body", string(body))...), known...)
}

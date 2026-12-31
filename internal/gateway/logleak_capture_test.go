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
	probe   func(*testing.T, *testlog.ProbeChecks)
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
	for _, pattern := range patterns {
		require.Equal(t, testlog.Upstream, logLeakGatewayRoutes[pattern].class, pattern)
	}
}

func TestLogLeakGT11GR1GR5GatewayTraffic(t *testing.T) {
	for pattern, route := range logLeakGatewayRoutes {
		var checks testlog.ProbeChecks
		if route.probe != nil {
			t.Run(pattern, func(t *testing.T) { route.probe(t, &checks) })
		} else {
			if route.class == testlog.Upstream {
				require.NotEmpty(t, route.success, "%s: upstream route must name its success case", pattern)
				require.NotEmpty(t, route.failure, "%s: upstream route must name its refusal case", pattern)
			}
			for _, name := range append([]string{route.success, route.failure}, route.extras...) {
				refusal := name == route.failure || name == "map member"
				checks.Run(t, name, refusal, func(t *testing.T) { logLeakGatewayCase(t, name, &checks) })
			}
		}
		t.Run("coverage "+pattern, func(t *testing.T) {
			require.NoError(t, testlog.CheckRouteClass(pattern, route.class, "", checks.Complete()))
		})
	}
	var directory testlog.ProbeChecks
	directory.Run(t, "directory", true, func(t *testing.T) { logLeakGatewayCase(t, "directory", &directory) })
	t.Run("coverage directory", func(t *testing.T) { require.True(t, directory.Executed()) })
}

func logLeakGatewayCase(t *testing.T, name string, checks *testlog.ProbeChecks) {
	t.Helper()

	s := testlog.For("GT-11/" + name)
	capture := testlog.Start(t)
	f := newSiteMapFixture()
	g := &logLeakContent{graphContent: f.g, s: s, fail: true}
	host := s.Path + ".example.org"
	policy, _, _ := newTestPolicy(t, "domain "+host+"\n", &fakeTXTLookup{records: []string{"ordfs=" + f.origin}})
	path, want, status, served := "/", "<h1>home</h1>", http.StatusOK, f.index
	for outpoint := range f.g.nodes {
		s.RegisterExact("fixture content outpoint", outpoint)
		txid, _, _ := strings.Cut(outpoint, "_")
		s.RegisterExact("fixture content transaction ID", txid)
	}
	var upstream atomic.Int32
	outpoint := s.TxID + "_0"
	switch name {
	case "map":
		// Use the default site-map root fixture.
	case "non-map":
		f.v.versions[f.origin] = []string{f.origin}
		want, served = "old root", f.origin
	case "direct content":
		path, want, served = "/content/"+outpoint, "direct content", outpoint
		f.g.set(outpoint, want)
		g.fail = false
	case "mapped path":
		path, want, served = "/"+s.Path, "mapped content", f.about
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
	case "directory":
		host, path, want, status = "api.example.org", "/content/"+outpoint+"/", "content not found\n", http.StatusNotFound
	default:
		t.Fatalf("unknown gateway log-leak case %q", name)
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
	if status == http.StatusOK {
		testlog.FreshWrite(func(fresh string) {
			want = s.Body + "-" + fresh
			s.RegisterExact("fresh site body", want)
			f.g.set(served, want)
			f.g.set(f.exact, s.Upstream)
		}).BeforeRequest()
	}
	ts := httptest.NewUnstartedServer(router)
	ts.Config.ErrorLog = capture.ErrorLog()
	ts.Start()
	defer ts.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path+"?probe="+s.Query, nil)
	require.NoError(t, err)
	req.Host = host
	req.Header.Set("Referer", "https://client.example/"+s.Referer)
	pattern := "/"
	if name == "directory" {
		pattern = "/content/{origin}/{path...}"
	} else {
		require.True(t, s.ContainsSentinel(req.Host))
		switch name {
		case "direct content", "request locator":
			pattern = "/content/{locator}"
		case "mapped path", "mapped path error":
			pattern = "/{sitePath...}"
		}
	}
	testlog.AuditRequest(t, req, pattern, s, nil)
	res, err := ts.Client().Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	require.NoError(t, err)
	ts.Close()
	require.Equal(t, status, res.StatusCode)
	require.Equal(t, want, string(body))
	headers := res.Header.Clone()
	if status == http.StatusOK {
		media := f.g.contentTypes[served]
		if media == "" {
			media = "text/html"
		}
		checks.Success(t, headers, media, f.g.calls[served])
		for key, value := range map[string]string{
			originHeader: f.origin, outpointHeader: served, siteMapHeader: f.mapOut, "ETag": `"` + served + `"`,
		} {
			// Direct content returns its origin and outpoint without a site map or ETag.
			if key == siteMapHeader && (name == "non-map" || name == "direct content") || key == "ETag" && name == "direct content" {
				require.Empty(t, headers.Values(key))
				continue
			}
			require.Equal(t, []string{value}, headers.Values(key), key)
			headers.Del(key)
		}
	} else {
		expected := http.Header{
			"Content-Type":           {"text/plain; charset=utf-8"},
			"X-Content-Type-Options": {"nosniff"},
		}
		if name == "directory" {
			require.Positive(t, upstream.Load())
		} else {
			require.Positive(t, g.failed.Load())
			expected.Set("Access-Control-Allow-Origin", "*")
			expected.Set("Access-Control-Expose-Headers", originHeader+", "+outpointHeader)
			if name == "map member" || name == "mapped path error" {
				expected.Set("Access-Control-Expose-Headers", originHeader+", "+outpointHeader+", "+siteMapHeader)
			}
		}
		testlog.RequireRefusalHeaders(t, expected, headers.Clone(), []string{"Date", "Content-Length"}, string(body))
	}
	testlog.RequireResponseJSON(t, res.StatusCode, headers, body)
	found := append(s.InOutput(capture.Finish()), s.InHeaders(headers)...)
	found = append(found, s.InHeaders(res.Trailer)...)
	if status != http.StatusOK {
		found = append(found, s.Find("body", string(body))...)
	}
	testlog.Check(t, found)
}

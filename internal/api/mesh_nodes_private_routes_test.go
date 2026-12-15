package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
)

type privateCensusSpentChecker func(context.Context, string) (spendwatch.DetailedResult, error)

func (f privateCensusSpentChecker) CheckDetailed(ctx context.Context, outpoint string) (spendwatch.DetailedResult, error) {
	return f(ctx, outpoint)
}

type privateHeartbeatPrivacyValues struct {
	identity string
	node     string
	version  string
	height   uint32
	topic    string
	meshURL  string
	apiURL   string
	ip       string
}

func (v privateHeartbeatPrivacyValues) sentinels() []string {
	return []string{v.identity, v.node, v.version, strconv.FormatUint(uint64(v.height), 10), v.topic, v.meshURL, v.apiURL, v.ip}
}

type privacyGETResponse struct {
	code    int
	body    string
	headers http.Header
}

type publicGETAllowedResponse struct {
	status int
	reason string
}

// These routes cannot reach a successful read in this isolated census
// fixture. Their exact refusal is still dispatched and privacy-checked.
var publicGETAllowlist = map[string]publicGETAllowedResponse{
	"GET /f/{id}": {
		status: http.StatusNotFound,
		reason: "a valid feed ID and X-Anvil-Queue-Secret are issued together to a feed member",
	},
	"GET /content/{origin}": {
		status: http.StatusBadGateway,
		reason: "a valid content origin needs transaction bytes from an external or local transaction source",
	},
	"GET /content/{origin}/{path...}": {
		status: http.StatusBadGateway,
		reason: "the isolated census fixture has no transaction source for the directory map or its entry",
	},
	"GET /overlay/topics": {
		status: http.StatusNotFound,
		reason: "this release route is mounted on the separate overlay-engine handler, not Server.Handler",
	},
	"GET /overlay/services": {
		status: http.StatusNotFound,
		reason: "this release route is mounted on the separate overlay-engine handler, not Server.Handler",
	},
	"GET /tx/{txid}/status": {
		status: http.StatusServiceUnavailable,
		reason: "transaction status requires the daemon's external proof fetcher, intentionally absent from the fixture",
	},
}

// These routes have a documented normal empty/miss response in the sweep's
// empty stores. Listing them explicitly keeps all other non-2xx answers loud.
var publicGETEmptyStatuses = map[string]map[int]string{
	"GET /tx/{txid}/beef":         {http.StatusNotFound: "the valid transaction ID is absent"},
	"GET /topics/{topic...}":      {http.StatusNotFound: "the heartbeat topic is empty after privacy filtering"},
	"GET /identity/{pubkey}":      {http.StatusNotFound: "the unlisted identity has no public envelope"},
	"GET /app/{name}":             {http.StatusNotFound: "the app catalog is empty"},
	"GET /explorer":               {http.StatusNotFound: "no explorer fallback is configured"},
	"GET /cdn/{objectID}":         {http.StatusNotFound: "the valid object ID is absent"},
	"GET /findHeaderHexForHeight": {http.StatusNotFound: "height zero is absent from this isolated header store"},
	"GET /chaintracks/v2/header/hash/{hash}": {
		http.StatusNotFound: "the valid header hash is absent",
	},
	"GET /.well-known/ohttp-gateway": {
		http.StatusNotFound: "the optional OHTTP gateway is disabled",
	},
}

var publicGETRedirectStatuses = map[string]map[int]string{
	"GET /{$}": {http.StatusFound: "the documented root redirect reaches /explorer"},
}

var publicGETStreamPaths = map[string]string{
	"GET /data/subscribe":              "/data/subscribe?topic=mesh:heartbeat",
	"GET /mempool/watch/subscribe":     "/mempool/watch/subscribe?address=1PrivacySweepAddress",
	"GET /chaintracks/v2/tip/stream":   "/chaintracks/v2/tip/stream",
	"GET /chaintracks/v2/reorg/stream": "/chaintracks/v2/reorg/stream",
}

func assertRegisteredPublicGETsHideIdentity(t *testing.T, server *Server, unlisted *privateCensusTestNode) {
	t.Helper()
	patterns := registeredReleaseRoutes(t)
	classes := releaseRouteClasses()
	public := make([]string, 0, len(patterns))
	for pattern := range patterns {
		if !strings.HasPrefix(pattern, http.MethodGet+" ") {
			continue
		}
		class, classified := classes[pattern]
		if !classified {
			t.Fatalf("registered GET route %s has no public/identity classification", pattern)
		}
		if !class.identity {
			public = append(public, pattern)
		}
	}
	sort.Strings(public)
	private := unlisted.heartbeatPrivacyValues()
	for _, pattern := range public {
		pattern := pattern
		t.Run(strings.TrimPrefix(pattern, http.MethodGet+" "), func(t *testing.T) {
			if streamPath, stream := publicGETStreamPaths[pattern]; stream {
				exercisePrivacyStreamGET(t, server, unlisted, pattern, streamPath)
				return
			}
			if looksLikeStream(pattern) {
				t.Fatalf("new public stream route %s needs a bounded live-context exercise", pattern)
			}
			for _, path := range instantiatePublicGETs(pattern, private.identity) {
				response := servePrivacyGET(t, server, path)
				assertPublicGETServed(t, pattern, path, response)
				assertPrivacyResponse(t, path, response, private)
			}
		})
	}
}

func instantiatePublicGETs(pattern, identity string) []string {
	path := instantiatePublicGETPath(pattern, identity)
	queries := map[string]url.Values{
		"GET /headers/range":              {"from": {"0"}, "count": {"1"}},
		"GET /findHeaderHexForHeight":     {"height": {"0"}},
		"GET /findHeaderHexForBlockHash":  {"hash": {strings.Repeat("0", 64)}},
		"GET /getHeaders":                 {"height": {"0"}, "count": {"1"}},
		"GET /chaintracks/v2/headers":     {"height": {"0"}, "count": {"1"}},
		"GET /chaintracks/v2/headers.bin": {"height": {"0"}, "count": {"1"}},
		"GET /data":                       {"topic": {"mesh:heartbeat"}},
		"GET /overlay/lookup":             {"topic": {"mesh:heartbeat"}},
		"GET /mempool/watch/history":      {"address": {"1PrivacySweepAddress"}, "limit": {"1"}},
	}
	if query := queries[pattern]; query != nil {
		path += "?" + query.Encode()
	}
	return []string{path}
}

func instantiatePublicGETPath(pattern, identity string) string {
	path := strings.TrimPrefix(pattern, http.MethodGet+" ")
	if path == "/{$}" {
		return "/"
	}
	for {
		start := strings.IndexByte(path, '{')
		if start < 0 {
			return path
		}
		endOffset := strings.IndexByte(path[start:], '}')
		if endOffset < 0 {
			return path
		}
		end := start + endOffset
		name := strings.TrimSuffix(path[start+1:end], "...")
		replacement := "test"
		switch name {
		case "pubkey":
			replacement = identity
		case "txid", "hash", "objectID":
			replacement = strings.Repeat("0", 64)
		case "origin":
			replacement = strings.Repeat("0", 64) + "_0"
		case "height", "vout":
			replacement = "0"
		case "topic":
			replacement = "mesh:heartbeat"
		}
		path = path[:start] + replacement + path[end+1:]
	}
}

func servePrivacyGET(t *testing.T, server *Server, path string) privacyGETResponse {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return privacyGETResponse{code: recorder.Code, body: recorder.Body.String(), headers: recorder.Header().Clone()}
}

func assertPublicGETServed(t *testing.T, pattern, path string, response privacyGETResponse) {
	t.Helper()
	if response.code >= 200 && response.code < 300 {
		return
	}
	if reason := publicGETEmptyStatuses[pattern][response.code]; reason != "" {
		t.Logf("%s reached documented empty response %d: %s", path, response.code, reason)
		return
	}
	if reason := publicGETRedirectStatuses[pattern][response.code]; reason != "" {
		t.Logf("%s reached documented redirect %d: %s", path, response.code, reason)
		return
	}
	if allowed, ok := publicGETAllowlist[pattern]; ok && response.code == allowed.status {
		t.Logf("%s is allowlisted at status %d: %s", path, response.code, allowed.reason)
		return
	}
	t.Fatalf("public GET %s did not reach a normal read answer: status=%d body=%s", path, response.code, response.body)
}

func assertPrivacyResponse(t *testing.T, label string, response privacyGETResponse, private privateHeartbeatPrivacyValues) {
	t.Helper()
	haystack := strings.ToLower(response.body + "\n" + fmt.Sprint(response.headers))
	for _, sentinel := range private.sentinels() {
		if strings.Contains(haystack, strings.ToLower(sentinel)) {
			t.Fatalf("public GET %s exposed unlisted heartbeat field %q: %s", label, sentinel, haystack)
		}
	}
}

type privacyStreamRecorder struct {
	*httptest.ResponseRecorder
	opened chan struct{}
	once   sync.Once
}

func newPrivacyStreamRecorder() *privacyStreamRecorder {
	return &privacyStreamRecorder{ResponseRecorder: httptest.NewRecorder(), opened: make(chan struct{})}
}

func (r *privacyStreamRecorder) Flush() {
	r.once.Do(func() { close(r.opened) })
	r.ResponseRecorder.Flush()
}

func exercisePrivacyStreamGET(t *testing.T, server *Server, unlisted *privateCensusTestNode, pattern, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	request := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	recorder := newPrivacyStreamRecorder()
	done := make(chan struct{})
	ready := recorder.opened
	if pattern == "GET /data/subscribe" {
		ready = make(chan struct{})
		var once sync.Once
		server.sseHub.onSubscribe = func(topic string) {
			if topic == "mesh:heartbeat" {
				once.Do(func() { close(ready) })
			}
		}
		defer func() { server.sseHub.onSubscribe = nil }()
	}
	go func() {
		server.Handler().ServeHTTP(recorder, request)
		close(done)
	}()
	select {
	case <-ready:
		unlisted.publishHeartbeat()
	case <-done:
		// The status assertion below explains an early handler return.
	case <-ctx.Done():
		t.Fatalf("public stream %s did not open before its bounded deadline", path)
	}
	<-done
	response := privacyGETResponse{code: recorder.Code, body: recorder.Body.String(), headers: recorder.Header().Clone()}
	if response.code < 200 || response.code >= 300 {
		t.Fatalf("public stream %s did not reach its live response path: status=%d body=%s", path, response.code, response.body)
	}
	assertPrivacyResponse(t, path, response, unlisted.heartbeatPrivacyValues())
}

func looksLikeStream(pattern string) bool {
	return strings.Contains(pattern, "/subscribe") || strings.Contains(pattern, "/stream")
}

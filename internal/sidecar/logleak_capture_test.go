package sidecar

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakGT12GR2Sidecar(t *testing.T) {
	t.Run("proxy across restart", logLeakSidecarProxy)
	t.Run("control events", logLeakSidecarControl)
}

func logLeakSidecarProxy(t *testing.T) {
	s := testlog.For("GT-12")
	capture := testlog.Start(t)
	var calls atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != s.Body || r.URL.Query().Get("value") != s.Query {
			t.Errorf("unexpected upstream request: %s %q %v", r.URL, body, err)
		}
		w.Header().Set("X-Upstream-Detail", s.Upstream)
		w.WriteHeader(http.StatusPaymentRequired)
		fmt.Fprint(w, s.Upstream)
	}))
	upstream.Config.ErrorLog = capture.ErrorLog()
	upstream.Start()
	defer upstream.Close()

	dir := t.TempDir()
	first := New(dir, slog.Default())
	require.NoError(t, first.Add(DefaultEntry("fixture", upstream.URL)))
	for _, registry := range []*Registry{first, New(dir, slog.Default())} {
		require.NoError(t, registry.Load())
		registry.probe(t.Context(), registry.services["fixture"])
		entry, ok := registry.Get("fixture")
		require.True(t, ok)
		require.True(t, registry.Healthy(entry.Name))
		req := httptest.NewRequest(http.MethodPost, "/svc/fixture/"+s.Path+"?value="+s.Query, strings.NewReader(s.Body))
		w := httptest.NewRecorder()
		failure := registry.Forward(w, req, entry, Caller{IdentityKey: "unknown"})
		require.Equal(t, Unavailable(http.StatusBadGateway), failure)
		require.Empty(t, w.Body.String())
		testlog.Check(t, s.InHeaders(w.Result().Header))
		testlog.Check(t, s.Find("failure", fmt.Sprint(failure)))
	}
	require.EqualValues(t, 2, calls.Load())
	upstream.Close()
	testlog.Check(t, s.InOutput(capture.Finish()))
}

var logLeakControlRows = map[string]struct {
	class      testlog.RouteClass
	localStore string
	probe      func(*testing.T, string)
}{
	"/sidecar/v1/events": {testlog.Local, "local side-car event journal and cursor", logLeakSidecarControlEvents},
}

func missingLogLeakControlRows(t *testing.T, mux *http.ServeMux) []string {
	t.Helper()
	var missing []string
	for _, pattern := range testlog.MuxPatterns(t, mux) {
		if logLeakControlRows[pattern].probe == nil {
			missing = append(missing, pattern)
		}
	}
	slices.Sort(missing)
	return missing
}

func TestLogLeakGT13GR6SidecarControlInventory(t *testing.T) {
	mux := (&Control{}).controlMux()
	require.Empty(t, missingLogLeakControlRows(t, mux))
	require.Len(t, testlog.MuxPatterns(t, mux), len(logLeakControlRows), "stale control rows")
	counts := make(map[testlog.RouteClass]int)
	for pattern, row := range logLeakControlRows {
		require.NoError(t, testlog.CheckRouteClass(pattern, row.class, row.localStore, false))
		counts[row.class]++
	}
	t.Logf("Side-car control: %d no_input, %d local, %d upstream", counts[testlog.NoInput], counts[testlog.Local], counts[testlog.Upstream])
	mux.HandleFunc("GET /sidecar/v1/planted", http.NotFound)
	require.Equal(t, []string{"GET /sidecar/v1/planted"}, missingLogLeakControlRows(t, mux))
}

func logLeakSidecarControl(t *testing.T) {
	for path, row := range logLeakControlRows {
		t.Run(path, func(t *testing.T) { row.probe(t, path) })
	}
}

func logLeakSidecarControlEvents(t *testing.T, path string) {
	s := testlog.For("GT-12/control")
	capture := testlog.Start(t)
	fixture := eventControl(t, "chain.tip")
	defer fixture.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	// Pin the journal's page marker so a canned 200 cannot satisfy this probe.
	fixture.journal.droppedN.Store(23)
	for i, row := range []struct {
		name, method, query, code string
		status                    int
		signed                    bool
	}{
		{"page", http.MethodGet, "?after=17", "", http.StatusOK, true},
		{"query", http.MethodGet, "?limit=" + s.Query, "ERR_SIDECAR_QUERY", 400, true},
		{"scope", http.MethodGet, "?families=" + s.Query, "ERR_SIDECAR_SCOPE", 403, true},
		{"auth", http.MethodGet, "?probe=" + s.Query, "ERR_SIDECAR_AUTH", 401, false},
		{"method", http.MethodPost, "?probe=" + s.Query, "ERR_SIDECAR_METHOD_NOT_ALLOWED", 405, false},
		{"body limit", http.MethodGet, "?probe=" + s.Query, "ERR_SIDECAR_BODY_TOO_LARGE", 413, false},
		{"concurrency", http.MethodGet, "", "ERR_SIDECAR_CONCURRENCY", 429, true},
		{"journal opening", http.MethodGet, "", "ERR_SIDECAR_JOURNAL_OPENING", 503, true},
		{"journal fault", http.MethodGet, "", "ERR_SIDECAR_JOURNAL", 503, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			switch row.name {
			case "concurrency":
				for range 4 {
					require.True(t, fixture.acquireRead(fixture.entry.Name))
					defer fixture.releaseRead(fixture.entry.Name)
				}
			case "journal opening", "journal fault":
				fixture.journal.mu.Lock()
				opening, fault := fixture.journal.opening, fixture.journal.fault
				fixture.journal.opening = row.name == "journal opening"
				fixture.journal.fault = row.name == "journal fault"
				fixture.journal.mu.Unlock()
				defer func() {
					fixture.journal.mu.Lock()
					fixture.journal.opening, fixture.journal.fault = opening, fault
					fixture.journal.mu.Unlock()
				}()
			}
			var payload string
			if !row.signed {
				payload = s.Body
			}
			if row.name == "body limit" {
				payload = strings.Repeat(s.Body, int(maxControlBody)/len(s.Body)+1)
			}
			r, err := http.NewRequestWithContext(t.Context(), row.method,
				"http://"+fixture.addr+path+row.query, strings.NewReader(payload))
			require.NoError(t, err)
			r.Header.Set("Referer", "https://client.example/"+s.Referer)
			r.Header.Set(HeaderName, s.Path)
			if row.signed {
				signEventRequest(r, fixture.entry.Name, fixture.secret, uint64(i+1), time.Now(), []byte(payload))
			}
			res, err := client.Do(r)
			require.NoError(t, err)
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			require.NoError(t, err)
			require.Equal(t, row.status, res.StatusCode, string(body))
			require.Equal(t, "application/json", res.Header.Get("Content-Type"))
			require.Equal(t, "no-store", res.Header.Get("Cache-Control"))
			testlog.RequireResponseJSON(t, res.StatusCode, res.Header, body)
			if row.status == http.StatusOK {
				var page eventPage
				require.NoError(t, json.Unmarshal(body, &page))
				require.EqualValues(t, 17, page.Next)
				require.EqualValues(t, 23, page.Dropped)
				require.Empty(t, page.Events)
			} else {
				require.JSONEq(t, fmt.Sprintf(`{"status":"error","code":%q}`, row.code), string(body))
			}
			if row.name == "method" {
				require.Equal(t, http.MethodGet, res.Header.Get("Allow"))
			}
			if row.name == "journal opening" {
				require.Equal(t, "1", res.Header.Get("Retry-After"))
			}
			testlog.Check(t, append(s.InHeaders(res.Header), s.Find("body", string(body))...))
		})
	}
	fixture.Close()
	testlog.Check(t, s.InOutput(capture.Finish()))
}

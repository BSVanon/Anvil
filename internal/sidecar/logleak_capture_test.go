package sidecar

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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

// The worker sees a new signed request ID, timestamp and signature on each
// forward. Register them before inspecting the daemon capture or any reply.
func logLeakForwardMetadata(t *testing.T, s *testlog.Sentinels, h http.Header) {
	t.Helper()
	for _, name := range []string{HeaderRequestID, HeaderTimestamp, HeaderSignature} {
		value := h.Get(name)
		require.NotEmpty(t, value, name)
		s.RegisterExact("forwarded "+name, value)
	}
}

func logLeakSidecarProxy(t *testing.T) {
	s := testlog.For("GT-12")
	capture := testlog.Start(t)
	var calls atomic.Int32
	var checks testlog.ProbeChecks
	forwarded := make(chan http.Header, 4)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		calls.Add(1)
		forwarded <- r.Header.Clone()
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != s.Body || r.URL.Query().Get("value") != s.Query {
			t.Errorf("unexpected upstream request: %s %q %v", r.URL, body, err)
		}
		if r.URL.Path == "/"+s.Path+"/"+s.Form {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"served":true}`)
			return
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
	require.NoError(t, first.Add(DefaultEntry(s.Form, upstream.URL)))
	for i, registry := range []*Registry{first, New(dir, slog.Default())} {
		require.NoError(t, registry.Load())
		registry.probe(t.Context(), registry.services[s.Form])
		entry, ok := registry.Get(s.Form)
		require.True(t, ok)
		require.True(t, registry.Healthy(entry.Name))
		for _, success := range []bool{true, false} {
			checks.Run(t, fmt.Sprintf("registry %d/success=%t", i, success), !success, func(t *testing.T) {
				path := "/svc/" + s.Form + "/" + s.Path
				if success {
					path += "/" + s.Form
				}
				req := httptest.NewRequest(http.MethodPost, path+"?value="+s.Query, strings.NewReader(s.Body))
				req.Header.Set("Referer", "https://client.example/"+s.Referer)
				testlog.AuditRequest(t, req, "/svc/{name}/{path...}", s, nil)
				before := calls.Load()
				w := httptest.NewRecorder()
				failure := registry.Forward(w, req, entry, Caller{IdentityKey: s.Address})
				visits := calls.Load() - before
				require.EqualValues(t, 1, visits)
				logLeakForwardMetadata(t, &s, <-forwarded)
				if success {
					require.Nil(t, failure)
					require.Equal(t, http.StatusOK, w.Code)
					require.JSONEq(t, `{"served":true}`, w.Body.String())
					checks.Success(t, w.Result().Header, "application/json", int(visits))
				} else {
					require.Equal(t, Unavailable(http.StatusBadGateway), failure)
					require.Empty(t, w.Body.String())
					testlog.RequireRefusalHeaders(t, http.Header{}, w.Result().Header, nil, "")
				}
				testlog.Check(t, s.InHeaders(w.Result().Header))
				testlog.Check(t, s.Find("body", w.Body.String()))
				testlog.Check(t, s.Find("failure", fmt.Sprint(failure)))
			})
		}
	}
	t.Run("coverage", func(t *testing.T) { require.True(t, checks.Complete()) })
	require.EqualValues(t, 4, calls.Load())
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
	fixture := eventControl(t, "chain.tip", "chain.reorg")
	defer fixture.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	// Pin the journal's page marker so a canned 200 cannot satisfy this probe.
	const after, dropped, height = "00000000000000000002", 230131, 440137
	fixture.journal.droppedN.Store(dropped)
	s.RegisterExact("event cursor", after)
	s.RegisterExact("event page limit", "317")
	s.RegisterExact("event drop count", strconv.Itoa(dropped))
	s.RegisterExact("fresh tip height", strconv.Itoa(height))
	s.RegisterExact("control entry name", fixture.entry.Name)
	var freshHash string
	testlog.FreshWrite(func(fresh string) {
		freshHash = testHash(fresh).String()
		s.RegisterExact("fresh event hash", freshHash)
		decoy := testHash("reorg-" + fresh)
		s.RegisterExact("reorg decoy", decoy.String())
		fixture.journal.RecordReorg(height, decoy, 1)
		fixture.journal.RecordTip(height, testHash(fresh))
	}).BeforeRequest()
	waitForSeq(t, fixture.journal, 2)
	query := eventQuery{limit: 1}
	query.families[chainTip] = true
	storedPage, _, expired, err := fixture.journal.read(t.Context(), query)
	require.NoError(t, err)
	require.False(t, expired)
	require.Len(t, storedPage.Events, 1)
	stored := storedPage.Events[0]
	require.JSONEq(t, fmt.Sprintf(`{"height":%d,"hash":%q}`, height, freshHash), string(stored.Data))
	s.RegisterExact("journal epoch", storedPage.Epoch)
	s.RegisterExact("fresh event timestamp", strconv.FormatInt(stored.Time, 10))
	var checks testlog.ProbeChecks
	for i, row := range []struct {
		name, method, query, code string
		status                    int
		signed                    bool
	}{
		{"page", http.MethodGet, "?families=chain.tip&limit=317", "", http.StatusOK, true},
		{"empty page", http.MethodGet, "?after=" + after, "", http.StatusOK, true},
		{"query", http.MethodGet, "?limit=" + s.Query, "ERR_SIDECAR_QUERY", 400, true},
		{"scope", http.MethodGet, "?families=" + s.Query, "ERR_SIDECAR_SCOPE", 403, true},
		{"auth", http.MethodGet, "?probe=" + s.Query, "ERR_SIDECAR_AUTH", 401, false},
		{"method", http.MethodPost, "?probe=" + s.Query, "ERR_SIDECAR_METHOD_NOT_ALLOWED", 405, false},
		{"body limit", http.MethodGet, "?probe=" + s.Query, "ERR_SIDECAR_BODY_TOO_LARGE", 413, false},
		{"concurrency", http.MethodGet, "", "ERR_SIDECAR_CONCURRENCY", 429, true},
		{"journal opening", http.MethodGet, "", "ERR_SIDECAR_JOURNAL_OPENING", 503, true},
		{"journal fault", http.MethodGet, "", "ERR_SIDECAR_JOURNAL", 503, true},
	} {
		checks.Run(t, row.name, row.status != http.StatusOK, func(t *testing.T) {
			switch row.name {
			case "concurrency":
				for range 4 {
					require.True(t, fixture.acquireRead(fixture.entry.Name))
					defer fixture.releaseRead(fixture.entry.Name)
				}
			case "journal opening", "journal fault":
				fixture.journal.mu.Lock()
				opening, fault, db := fixture.journal.opening, fixture.journal.fault, fixture.journal.db
				fixture.journal.opening = row.name == "journal opening"
				fixture.journal.fault = row.name == "journal fault"
				if fixture.journal.fault {
					fixture.journal.db = nil
				}
				fixture.journal.mu.Unlock()
				defer func() {
					fixture.journal.mu.Lock()
					fixture.journal.opening, fixture.journal.fault, fixture.journal.db = opening, fault, db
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
				signEventRequest(r, fixture.entry.Name, fixture.secret, 847173+uint64(i), time.Now(), []byte(payload))
				for _, name := range []string{HeaderRequestID, HeaderTimestamp, HeaderSignature} {
					s.RegisterExact(name, r.Header.Get(name))
				}
			}
			testlog.AuditRequest(t, r, path, s, map[testlog.RequestValue]string{
				{Surface: "query", Name: "families", Value: "chain.tip"}: "selects the tip family and withholds the reorg decoy",
			})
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
				expected := eventPage{Next: 2, Oldest: 1, Dropped: dropped, Epoch: storedPage.Epoch, Events: []Event{}}
				if row.name == "page" {
					expected.Events = []Event{stored}
				}
				checks.Success(t, res.Header, "application/json", 1)
				want, err := json.Marshal(expected)
				require.NoError(t, err)
				require.JSONEq(t, string(want), string(body))
				require.ElementsMatch(t, s.Find("body", string(want)), s.Find("body", string(body)))
			} else {
				require.JSONEq(t, fmt.Sprintf(`{"status":"error","code":%q}`, row.code), string(body))
				expected := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}
				if row.name == "method" {
					expected.Set("Allow", http.MethodGet)
				}
				if row.name == "journal opening" {
					expected.Set("Retry-After", "1")
				}
				testlog.RequireRefusalHeaders(t, expected, res.Header.Clone(), []string{"Date", "Content-Length"}, string(body))
				testlog.Check(t, s.Find("body", string(body)))
			}
			testlog.Check(t, append(s.InHeaders(res.Header), s.InHeaders(res.Trailer)...))

		})
	}
	t.Run("coverage", func(t *testing.T) { require.True(t, checks.Complete()) })
	fixture.Close()
	testlog.Check(t, s.InOutput(capture.Finish()))
}

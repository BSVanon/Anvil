package sidecar

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func scopedTestRequest(target, name, secret string, id uint64, body []byte) *http.Request {
	r := eventRequest(target, name, secret, id, time.Now(), body)
	fields, _ := controlRequestFields(r)
	fields.BodySHA256 = sha256.Sum256(body)
	r.Header.Set(HeaderSignature, SignScopedRequest(secret, fields, r.Header))
	r.Header.Set(HeaderBodySHA256, hex.EncodeToString(fields.BodySHA256[:]))
	return r
}

func scopedTestControl(t *testing.T, route ScopedRoute, logger *slog.Logger) (*Control, func(string) string) {
	t.Helper()
	r := New(t.TempDir(), logger)
	c := r.EnableControl(t.TempDir(), ":65535")
	c.SetScopedRoutes(func(*http.Request) ScopedRoute { return route })
	t.Cleanup(c.Close)
	return c, func(name string) string {
		entry := DefaultEntry(name, "http://127.0.0.1:1")
		entry.Scopes = []string{route.Scope}
		require.NoError(t, r.Add(entry))
		secret, ok := r.secrets.Secret(name)
		require.True(t, ok)
		return secret
	}
}

type scopedTestBody struct {
	read func()
}

func (b scopedTestBody) Read([]byte) (int, error) { b.read(); return 0, io.EOF }
func (b scopedTestBody) Close() error             { return nil }

func TestScopedAuthenticationPrecedesBodyAdmission(t *testing.T) {
	c, add := scopedTestControl(t, ScopedRoute{Scope: ScopeAdminWrite, MaxBody: 32 << 20,
		Serve: func(w http.ResponseWriter, _ *http.Request, _ ScopedGrant) { w.WriteHeader(http.StatusNoContent) }}, nil)
	secret := add("writer")
	submit := func(req *http.Request, size int64, wantStatus int, code string) {
		t.Helper()
		req.Body = scopedTestBody{read: func() { t.Error("rejected request read its body") }}
		req.ContentLength = size
		w := httptest.NewRecorder()
		c.serveScoped(w, req)
		require.Equal(t, wantStatus, w.Code)
		require.Contains(t, w.Body.String(), code)
	}
	submit(httptest.NewRequest("GET", "/test", nil), 128<<20, 401, "ERR_SIDECAR_AUTH")
	submit(scopedTestRequest("/test", "writer", "wrong-key", 1, nil), 32<<20, 401, "ERR_SIDECAR_AUTH")
	submit(scopedTestRequest("/test", "writer", secret, 2, nil), 128<<20, 413, "ERR_SIDECAR_BODY_TOO_LARGE")
	submit(scopedTestRequest("/test", "writer", secret, 2, nil), 128<<20, 401, "ERR_SIDECAR_AUTH")
	body := make([]byte, maxControlBody+1)
	req := scopedTestRequest("/test", "writer", secret, 3, body)
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	c.serveScoped(rec, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

	req = scopedTestRequest("/test", "writer", secret, 4, []byte("signed bytes"))
	req.Body = io.NopCloser(strings.NewReader("other bytes!"))
	rec = httptest.NewRecorder()
	c.serveScoped(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "actual body must match the signed digest")
}

func TestScopedOverlappingReadsHoldBothBudgets(t *testing.T) {
	for _, test := range []struct {
		name       string
		firstSize  int64
		targetSize int64
		sameEntry  bool
	}{
		{"per-entry slots", 1, 1, true},
		{"listener bytes", 32 << 20, 32 << 20, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, add := scopedTestControl(t, ScopedRoute{Scope: ScopeAdminWrite, MaxBody: 32 << 20}, nil)
			secret := add("first")
			name, targetSecret := "first", secret
			if !test.sameEntry {
				name, targetSecret = "second", add("second")
			}
			release := make(chan struct{})
			var inFlight sync.WaitGroup
			defer func() { close(release); inFlight.Wait() }()
			for id := range 2 {
				started := make(chan struct{})
				r := scopedTestRequest("/test", "first", secret, uint64(id+1), nil)
				r.Body = scopedTestBody{read: func() { close(started); <-release }}
				r.ContentLength = test.firstSize
				inFlight.Go(func() { c.serveScoped(httptest.NewRecorder(), r) })
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("admitted upload did not begin")
				}
			}
			r := scopedTestRequest("/test", name, targetSecret, 3, nil)
			r.ContentLength = test.targetSize
			r.Body = scopedTestBody{read: func() { t.Error("over-budget body was read") }}
			w := httptest.NewRecorder()
			c.serveScoped(w, r)
			require.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "ERR_SIDECAR_BODY_BUSY")
		})
	}
}

func TestScopedAuditRecordsAbortedAndCommittedStatus(t *testing.T) {
	for _, tc := range []struct {
		status int
		label  string
	}{
		{200, "200"}, {201, "201"}, {204, "204"}, {206, "206"},
		{301, "301"}, {302, "302"}, {304, "304"},
		{400, "400"}, {401, "401"}, {403, "403"}, {404, "404"}, {405, "405"}, {409, "409"},
		{413, "413"}, {415, "415"}, {422, "422"}, {429, "429"}, {499, "499"},
		{500, "500"}, {501, "501"}, {502, "502"}, {503, "503"}, {504, "504"},
		{100, "1xx"}, {202, "2xx"}, {307, "3xx"}, {418, "4xx"}, {599, "5xx"},
		{99, "unknown"}, {600, "unknown"},
	} {
		if got := scopedStatusLabel(tc.status); got != tc.label {
			t.Errorf("scopedStatusLabel(%d) = %q, want %q", tc.status, got, tc.label)
		}
	}

	var logs strings.Builder
	c, add := scopedTestControl(t, ScopedRoute{Pattern: "GET /test", Scope: ScopeAdminRead,
		Serve: func(w http.ResponseWriter, r *http.Request, _ ScopedGrant) {
			if r.URL.RawQuery == "commit-private-marker" {
				w.WriteHeader(http.StatusAccepted)
			}
			panic("handler panic")
		}}, slog.New(slog.NewTextHandler(&logs, nil)))
	secret := add("reader")
	for i, query := range []string{"abort-private-marker", "commit-private-marker"} {
		r := scopedTestRequest("/test?"+query, "reader", secret, uint64(i+1), nil)
		require.Panics(t, func() { c.serveScoped(httptest.NewRecorder(), r) })
	}
	r := httptest.NewRequest("UNRECOGNIZED", "/test", nil)
	c.serveScoped(httptest.NewRecorder(), r)
	require.Contains(t, logs.String(), `method=GET route="GET /test" status=aborted stream=""`)
	require.Contains(t, logs.String(), `method=GET route="GET /test" status=2xx stream=""`)
	require.Contains(t, logs.String(), `method=OTHER route="GET /test" status=401 stream=""`)
	require.NotContains(t, logs.String(), "status=202")
	require.NotContains(t, logs.String(), "private-marker")
	require.NotContains(t, logs.String(), "UNRECOGNIZED")
	require.NotContains(t, logs.String(), "handler panic")
}

func TestScopedRateRefusalsLeaveReplaySpaceForEvents(t *testing.T) {
	c, add := scopedTestControl(t, ScopedRoute{Scope: ScopePublish}, nil)
	const name = "publisher"
	secret := add(name)
	entry, ok := c.registry.Get(name)
	require.True(t, ok)
	entry.Events = []string{"chain.tip"}
	require.NoError(t, c.registry.Set(entry))
	waitForStartupCheck(t, c.journal)

	now := time.Now()
	refusals := 0
	for id := uint64(1); id <= maxRequestIDs+scopedBurst; id++ {
		req := scopedTestRequest("/test", name, secret, id, nil)
		_, _, _, status := c.admitScoped(req, ScopePublish, now)
		if id <= scopedBurst {
			require.Zero(t, status)
		} else if status == http.StatusTooManyRequests {
			refusals++
		}
	}
	refilled := now.Add(time.Second)
	// Check a fresh feed request with the shared replay cache still inside
	// its retention window. Then reuse a rate-refused ID on the scoped path.
	feed := eventRequest("/sidecar/v1/events?families=chain.tip", name, secret, maxRequestIDs+scopedBurst+1, refilled, nil)
	w := httptest.NewRecorder()
	c.withAuth(c.serveEvents)(w, feed)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	retry := scopedTestRequest("/test", name, secret, scopedBurst+1, nil)
	_, _, _, status := c.admitScoped(retry, ScopePublish, refilled)
	require.Zero(t, status)
	require.Equal(t, maxRequestIDs, refusals)
}

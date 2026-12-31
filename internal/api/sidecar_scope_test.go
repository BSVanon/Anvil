package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

type scopedFixture struct {
	*sidecar.Registry
	dir, base string
	client    *http.Client
	sequence  uint64
	logs      *sidecarAuditLog
	control   *sidecar.Control
}

type sidecarAuditLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *sidecarAuditLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *sidecarAuditLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type scopedCaller struct {
	entry  sidecar.Entry
	secret string
}

type scopedReply struct {
	status int
	body   string
	header http.Header
}

func newScopedFixture(t *testing.T, srv *Server, overlayLimit int64) *scopedFixture {
	t.Helper()
	dir := t.TempDir()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0600))
	logs := new(sidecarAuditLog)
	registry := sidecar.New(dir, slog.New(slog.NewTextHandler(logs, nil)))
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	srv.SetSidecarControl(control, overlayLimit, overlayLimit)
	srv.SetSidecars(registry)
	return &scopedFixture{Registry: registry, control: control, dir: dir, base: "http://" + addr, logs: logs,
		client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (f *scopedFixture) add(t *testing.T, name string, scopes, events []string) scopedCaller {
	t.Helper()
	entry := sidecar.DefaultEntry(name, "http://127.0.0.1:1")
	entry.Scopes, entry.Events = scopes, events
	require.NoError(t, f.Add(entry))
	secret, found := sidecar.NewSecrets(f.dir).Secret(name)
	require.True(t, found)
	return scopedCaller{entry: entry, secret: secret}
}

func (f *scopedFixture) request(t *testing.T, method, path string, body []byte) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, f.base+path, bytes.NewReader(body))
	require.NoError(t, err)
	return r
}

func (f *scopedFixture) sign(r *http.Request, caller scopedCaller, body []byte, stamp time.Time) {
	f.sequence++
	fields := sidecar.RequestFields{Method: r.Method, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery,
		Name: caller.entry.Name, Timestamp: stamp.Unix(), RequestID: fmt.Sprintf("%016x", f.sequence), BodySHA256: sha256.Sum256(body)}
	r.Header.Set(sidecar.HeaderName, fields.Name)
	r.Header.Set(sidecar.HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
	r.Header.Set(sidecar.HeaderRequestID, fields.RequestID)
	if strings.HasPrefix(r.URL.Path, "/sidecar/v1/") {
		r.Header.Set(sidecar.HeaderSignature, sidecar.SignRequest(caller.secret, fields))
		return
	}
	r.Header.Set(sidecar.HeaderBodySHA256, hex.EncodeToString(fields.BodySHA256[:]))
	r.Header.Set(sidecar.HeaderSignature, sidecar.SignScopedRequest(caller.secret, fields, r.Header))
}

func (f *scopedFixture) send(t *testing.T, r *http.Request) scopedReply {
	t.Helper()
	response, err := f.client.Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return scopedReply{status: response.StatusCode, body: string(body), header: response.Header}
}

func (f *scopedFixture) call(t *testing.T, caller scopedCaller, method, path string, body []byte) scopedReply {
	t.Helper()
	r := f.request(t, method, path, body)
	f.sign(r, caller, body, time.Now())
	return f.send(t, r)
}

func TestScopedSidecarAuthAndReload(t *testing.T) {
	srv := testServer(t)
	t.Cleanup(srv.Close)
	f := newScopedFixture(t, srv, 0)
	events := f.add(t, "events-only", nil, []string{"chain.tip"})
	require.Equal(t, http.StatusNotFound, f.call(t, events, "GET", "/admin/node", nil).status)
	// The event grant is used even before the journal finishes opening.
	event := f.call(t, events, "GET", "/sidecar/v1/events?families=chain.tip", nil)
	if event.status != http.StatusOK {
		require.Equal(t, http.StatusServiceUnavailable, event.status)
		require.Contains(t, event.body, "ERR_SIDECAR_JOURNAL_OPENING")
	}
	require.Equal(t, http.StatusForbidden, f.call(t, events, "GET", "/sidecar/v1/events?families=chain.reorg", nil).status)
	reader := f.add(t, "reader", []string{sidecar.ScopeAdminRead}, nil)
	fixed := f.send(t, f.request(t, "GET", "/sidecar/v1/events", nil))
	require.Equal(t, http.StatusUnauthorized, fixed.status)
	require.Contains(t, fixed.body, "ERR_SIDECAR_AUTH")
	checkUnauthorized := func(r *http.Request) {
		got := f.send(t, r)
		require.Equal(t, fixed.status, got.status)
		require.Equal(t, fixed.body, got.body)
		require.Equal(t, fixed.header.Get("Cache-Control"), got.header.Get("Cache-Control"))
	}
	checkUnauthorized(f.request(t, "GET", "/admin/node", nil))
	for _, test := range []struct {
		secret string
		stamp  time.Time
	}{
		{strings.Repeat("0", 64), time.Now()},
		{reader.secret, time.Now().Add(-time.Hour)},
	} {
		r := f.request(t, "GET", "/admin/node", nil)
		wrong := reader
		wrong.secret = test.secret
		f.sign(r, wrong, nil, test.stamp)
		checkUnauthorized(r)
	}
	oversized := f.request(t, "POST", "/admin/tx", make([]byte, (64<<10)+1))
	oversized.Header.Set("Expect", "100-continue")
	checkUnauthorized(oversized)

	r := f.request(t, "GET", "/admin/ohttp", nil)
	f.sign(r, reader, nil, time.Now())
	require.Equal(t, http.StatusOK, f.send(t, r).status)
	checkUnauthorized(r.Clone(r.Context()))
	require.Equal(t, http.StatusUnauthorized, f.call(t, events, "GET", "/admin/node", nil).status)
	require.Equal(t, http.StatusForbidden, f.call(t, reader, "GET", "/sidecar/v1/events", nil).status)

	// Keep the same listener and secret while removing admin_read by reload.
	editSidecarStateFile(t, f.dir, reader.entry.Name, "scopes", `["private_read"]`)
	require.NoError(t, f.Load())
	require.Equal(t, http.StatusUnauthorized, f.call(t, reader, "GET", "/admin/node", nil).status)
	require.Equal(t, http.StatusOK, f.call(t, reader, "GET", "/topics", nil).status)
	key, _, _ := newKeyWallet(t)
	private := &envelope.Envelope{Type: "data", Topic: "sample:private", Payload: `{"value":"private-payload"}`,
		Private: true, TTL: 60, Timestamp: time.Now().Unix()}
	private.Sign(key)
	require.NoError(t, srv.envelopeStore.Ingest(private))
	public := httptest.NewRecorder()
	srv.Handler().ServeHTTP(public, httptest.NewRequest("GET", "/data?topic=sample:private", nil))
	require.NotContains(t, public.Body.String(), "private-payload")
	scoped := f.call(t, reader, "GET", "/data?topic=sample:private", nil)
	require.Equal(t, http.StatusOK, scoped.status)
	require.Contains(t, scoped.body, "private-payload")
}

func TestScopedSidecarRouteBoundsAndAudit(t *testing.T) {
	srv := testServerWithPaymentGate(t, 100)
	t.Cleanup(srv.Close)
	const legacyLimit = 128 << 10
	(&legacyshim.Shim{MaxBodyBytes: legacyLimit}).Register(srv.Mux(), srv.CorsWrap)
	f := newScopedFixture(t, srv, legacyLimit)
	caller := f.add(t, "writer", []string{sidecar.ScopePublish, sidecar.ScopeOverlaySubmit, sidecar.ScopeAdminRead}, nil)

	const payload = "do-not-audit-this-body"
	body := bytes.Repeat([]byte(payload), 100)
	paid := httptest.NewRecorder()
	srv.Handler().ServeHTTP(paid, httptest.NewRequest("POST", "/data", bytes.NewReader(body)))
	require.Equal(t, http.StatusPaymentRequired, paid.Code)
	got := f.call(t, caller, "POST", "/data?proof=do-not-audit-this-query", body)
	require.Equal(t, http.StatusBadRequest, got.status, got.body) // Reaches envelope decoding.
	require.Equal(t, http.StatusBadRequest, f.call(t, caller, "POST", "/data", make([]byte, maxBRC31DefaultBody)).status)
	require.Equal(t, http.StatusRequestEntityTooLarge, f.call(t, caller, "POST", "/data", make([]byte, maxBRC31DefaultBody+1)).status)
	got = f.call(t, caller, "POST", "/overlay/submit", make([]byte, legacyLimit))
	require.NotEqual(t, http.StatusRequestEntityTooLarge, got.status, got.body)
	require.Equal(t, http.StatusRequestEntityTooLarge, f.call(t, caller, "POST", "/overlay/submit", make([]byte, legacyLimit+1)).status)
	f.call(t, caller, "GET", "/admin/channels/do-not-audit-this-id", nil)
	logs := f.logs.String()
	var records []string
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, `msg="sidecar scoped call"`) {
			records = append(records, line)
		}
	}
	require.Len(t, records, 6)
	require.Contains(t, records[0], `method=POST route="POST /data" status=400 stream=""`)
	require.Contains(t, records[1], `method=POST route="POST /data" status=400 stream=""`)
	require.Contains(t, records[2], `method=POST route="POST /data" status=413 stream=""`)
	require.Contains(t, records[4], `method=POST route="POST /overlay/submit" status=413 stream=""`)
	require.Contains(t, records[5], `route="GET /admin/channels/{id}"`)
	require.NotContains(t, logs, "sidecar=writer")
	require.NotContains(t, logs, "do-not-audit")
	require.NotContains(t, logs, caller.secret)
}

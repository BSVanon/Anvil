package sidecar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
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
)

type controlFixture struct {
	*Control
	dir, addr, secret string
	entry             Entry
}

func eventControl(t *testing.T, families ...string) controlFixture {
	t.Helper()
	return eventControlWith(t, 0, families...)
}

// eventControlWith sets the journal's maintenance interval before any worker
// starts when tick is positive.
func eventControlWith(t *testing.T, tick time.Duration, families ...string) controlFixture {
	t.Helper()
	dir := t.TempDir()
	port, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := port.Addr().String()
	require.NoError(t, port.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-control.json"), []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0644))
	registry := New(dir, nil)
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	if tick > 0 {
		control.journal.tick = tick
	}
	entry := DefaultEntry("demo", "http://127.0.0.1:1")
	entry.Events = families
	require.NoError(t, registry.Add(entry))
	waitForStartupCheck(t, control.journal)
	secret, found := registry.secrets.Secret(entry.Name)
	require.True(t, found)
	return controlFixture{control, dir, addr, secret, entry}
}

func eventRequest(target, name, secret string, id uint64, now time.Time, body []byte) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, bytes.NewReader(body))
	signEventRequest(r, name, secret, id, now, body)
	return r
}

func signEventRequest(r *http.Request, name, secret string, id uint64, now time.Time, body []byte) {
	fields := RequestFields{
		Method: r.Method, Path: r.URL.EscapedPath(), RawQuery: r.URL.RawQuery, Name: name,
		Timestamp: now.Unix(), RequestID: fmt.Sprintf("%016x", id), BodySHA256: sha256.Sum256(body),
	}
	r.Header.Set(HeaderName, name)
	r.Header.Set(HeaderRequestID, fields.RequestID)
	r.Header.Set(HeaderTimestamp, strconv.FormatInt(fields.Timestamp, 10))
	r.Header.Set(HeaderSignature, SignRequest(secret, fields))
}

func (f controlFixture) request(t *testing.T, query string, id uint64) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.withAuth(f.serveEvents)(w, eventRequest("/sidecar/v1/events"+query, f.entry.Name, f.secret, id, time.Now(), nil))
	return w
}

func TestControlReloadBindAndBodyCap(t *testing.T) {
	f := eventControl(t)
	require.Nil(t, f.listener)
	entry, ok := f.registry.Get(f.entry.Name)
	require.True(t, ok)
	entry.Events = []string{"chain.tip"}
	editTestState(t, f.registry, func(state *stateFile) { state.Entries = []Entry{entry} })
	require.NoError(t, f.registry.Load())
	waitForStartupCheck(t, f.journal)
	require.NotNil(t, f.listener)
	tcp, ok := f.listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.Equal(t, "127.0.0.1", tcp.IP.String())

	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for index, size := range []int{maxControlBody, maxControlBody + 1} {
		body := bytes.Repeat([]byte{'a'}, size)
		req, err := http.NewRequest(http.MethodGet, "http://"+f.addr+"/sidecar/v1/events", bytes.NewReader(body))
		require.NoError(t, err)
		signEventRequest(req, f.entry.Name, f.secret, uint64(index), time.Now(), body)
		response, err := client.Do(req)
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, []int{http.StatusOK, http.StatusRequestEntityTooLarge}[index], response.StatusCode)
	}
	resp, err := client.Get("http://" + f.addr + "/status")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	entry.Events = nil
	editTestState(t, f.registry, func(state *stateFile) { state.Entries = []Entry{entry} })
	require.NoError(t, f.registry.Load())
	require.Nil(t, f.listener)
	require.Eventually(t, func() bool { return journalIdle(f.journal) }, time.Second, time.Millisecond)
	conn, err := net.DialTimeout("tcp4", f.addr, time.Second)
	if conn != nil {
		conn.Close()
	}
	require.Error(t, err)
	_, err = os.Stat(filepath.Join(f.dir, "sidecar-events"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestControlAddress(t *testing.T) {
	f := eventControl(t)
	// An existing sidecar-control.json wins over a valid API port.
	f.apiListen = "[::]:7654"
	addr, err := f.address()
	require.NoError(t, err)
	require.Equal(t, f.addr, addr)
	require.NoError(t, os.Remove(f.config))
	addr, err = f.address()
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:8654", addr)
	require.NoError(t, os.WriteFile(f.config, []byte(fmt.Sprintf(`{"listen":%q}`, f.addr)), 0644))
	for _, apiListen := range []string{"", ":0", ":65000", "unix/socket"} {
		f.apiListen = apiListen
		addr, err := f.address()
		require.NoError(t, err)
		require.Equal(t, f.addr, addr)
	}
	for _, addr := range []string{"0.0.0.0:9500", "[::1]:9500", "localhost:9500", "127.0.0.1:0", "127.0.0.1:65536"} {
		require.NoError(t, os.WriteFile(f.config, []byte(fmt.Sprintf(`{"listen":%q}`, addr)), 0644))
		_, err := f.address()
		require.Error(t, err, addr)
	}
}

func TestControlRequestAuthentication(t *testing.T) {
	f := eventControl(t, "chain.tip")
	now := time.Now()
	handler := f.withAuth(func(w http.ResponseWriter, r *http.Request, e Entry, _ context.Context) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, []byte("body"), body)
		require.Equal(t, f.entry.Name, e.Name)
		w.WriteHeader(http.StatusNoContent)
	})
	request := func(name, secret string, id uint64, delta time.Duration) *http.Request {
		return eventRequest("/sidecar/v1/events?limit=1", name, secret, id, now.Add(delta), []byte("body"))
	}
	good := request(f.entry.Name, f.secret, 1, 0)
	w := httptest.NewRecorder()
	handler(w, good)
	require.Equal(t, http.StatusNoContent, w.Code)

	missing := request(f.entry.Name, f.secret, 2, 0)
	missing.Header.Del(HeaderSignature)
	tampered := request(f.entry.Name, f.secret, 3, 0)
	tampered.URL.RawQuery = "limit=2"
	bad := []*http.Request{
		request(f.entry.Name, "bad", 4, 0),
		request("unknown", f.secret, 5, 0),
		request(f.entry.Name, f.secret, 1, 0),
		request(f.entry.Name, f.secret, 6, 65*time.Second),
		request(f.entry.Name, f.secret, 7, -65*time.Second),
		missing, tampered,
	}
	var refusal string
	for _, r := range bad {
		w := httptest.NewRecorder()
		handler(w, r)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		require.Contains(t, w.Body.String(), "ERR_SIDECAR_AUTH")
		if refusal != "" {
			require.Equal(t, refusal, w.Body.String())
		}
		refusal = w.Body.String()
	}
}

func TestRequestSignatureFieldsAndReplayWindow(t *testing.T) {
	fields := RequestFields{
		Method: "GET", Path: "/sidecar/v1/events", RawQuery: "after=5",
		Name: "demo", Timestamp: 42, RequestID: "000000000000000a",
		BodySHA256: sha256.Sum256(nil),
	}
	sig := SignRequest("key", fields)
	require.Equal(t, "v1=3e549c8d8583bfa664ed87b43f36e4420c04f88f11f417646e596713900d4c91", sig)
	require.True(t, VerifyRequest("key", fields, "v1="+strings.ToUpper(sig[3:]), time.Unix(fields.Timestamp, 0)))
	for _, seconds := range []int64{-60, 60} {
		require.True(t, VerifyRequest("key", fields, sig, time.Unix(fields.Timestamp+seconds, 0)))
	}
	for _, field := range []*string{&fields.Method, &fields.Path, &fields.RawQuery, &fields.Name, &fields.RequestID} {
		original := *field
		*field += "\r\n"
		require.Empty(t, SignRequest("key", fields))
		*field = original
	}
	for _, id := range []string{"too-short", strings.Repeat("a", 65), strings.Repeat("g", 16)} {
		fields.RequestID = id
		require.Empty(t, SignRequest("key", fields))
	}
	now := time.Now()
	cache := replayCache{ids: make(map[string]struct{})}
	require.True(t, cache.add("000000000000000a", now, now))
	require.False(t, cache.add("000000000000000A", now.Add(DefaultMaxSkew), now))
	for i := 0; i < maxRequestIDs-1; i++ {
		require.True(t, cache.add(fmt.Sprintf("%016xff", i), now, now))
	}
	require.False(t, cache.add("ffffffffffffffff", now, now))
	require.True(t, cache.add("000000000000000a", now.Add(DefaultMaxSkew+replaySlack), now))
}

// A request stamped a skew ahead is accepted at t0 and stays acceptable until
// t0+120s, so its ID must be remembered past that, to the sub-second.
func TestReplayCacheCoversWholeAcceptanceSpan(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	stamp := t0.Add(60 * time.Second)
	cache := replayCache{ids: make(map[string]struct{})}
	require.True(t, cache.add("00000000000000aa", t0, stamp))
	require.False(t, cache.add("00000000000000aa", t0.Add(120*time.Second+500*time.Millisecond), stamp))
	require.False(t, cache.add("00000000000000aa", stamp.Add(DefaultMaxSkew+replaySlack).Add(-time.Millisecond), stamp))
	require.True(t, cache.add("00000000000000aa", stamp.Add(DefaultMaxSkew+replaySlack), stamp))
}

func TestEventReadConcurrency(t *testing.T) {
	f := eventControl(t, "chain.tip")
	var wg sync.WaitGroup
	start := make(chan struct{})
	acquired := make(chan bool, 32)
	for range cap(acquired) {
		wg.Go(func() {
			<-start
			acquired <- f.acquireRead(f.entry.Name)
		})
	}
	close(start)
	wg.Wait()
	close(acquired)
	n := 0
	for permit := range acquired {
		if permit {
			n++
		}
	}
	require.Equal(t, 4, n)
	w := f.request(t, "", 1)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Contains(t, w.Body.String(), "ERR_SIDECAR_CONCURRENCY")
	require.True(t, f.acquireRead("other"))
	f.releaseRead(f.entry.Name)
	require.Equal(t, http.StatusOK, f.request(t, "", 2).Code)
}

func TestEventReadWakeAndScope(t *testing.T) {
	f := eventControl(t, "watch.tx", "chain.tip")
	w := f.request(t, "?families=watch.tx,chain.reorg", 1)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), "ERR_SIDECAR_SCOPE")

	// Prime the lazy journal before starting the long poll. Opening the
	// database is covered separately and can legitimately return 503.
	f.journal.RecordTip(1, testHash("tip"))
	waitForOpen(t, f.journal)

	// The write can race with the long poll's snapshot without losing the notification.
	done := make(chan *httptest.ResponseRecorder, 1)
	started := make(chan struct{})
	go func() {
		w := httptest.NewRecorder()
		f.withAuth(func(w http.ResponseWriter, r *http.Request, e Entry, generation context.Context) {
			close(started)
			f.serveEvents(w, r, e, generation)
		})(w, eventRequest("/sidecar/v1/events?families=watch.tx&wait=10", f.entry.Name, f.secret, 2, time.Now(), nil))
		done <- w
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request failed to authenticate")
	}
	f.journal.RecordWatch("address", "txid", "")
	select {
	case w := <-done:
		require.Equal(t, http.StatusOK, w.Code)
		var page eventPage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(t, page.Events, 1)
		require.Equal(t, uint64(2), page.Next)
		require.Equal(t, uint64(1), page.Oldest)
	case <-time.After(4 * time.Second):
		t.Fatal("long poll did not wake")
	}
}

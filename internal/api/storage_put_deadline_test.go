package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// putDeadlineWriter records the write deadlines a handler sets on its writer.
type putDeadlineWriter struct {
	http.ResponseWriter
	mu    sync.Mutex
	calls []time.Time
}

func (p *putDeadlineWriter) SetWriteDeadline(t time.Time) error {
	p.mu.Lock()
	p.calls = append(p.calls, t)
	p.mu.Unlock()
	return nil
}

// withPutServer returns a request whose context names a listener with the
// given write timeout (nil: no listener, as with a recorder).
func withPutServer(writeTimeout *time.Duration) *http.Request {
	req := httptest.NewRequest(http.MethodPut, "/put", nil)
	if writeTimeout != nil {
		ctx := context.WithValue(req.Context(), http.ServerContextKey, &http.Server{WriteTimeout: *writeTimeout})
		req = req.WithContext(ctx)
	}
	return req
}

// Before the body is in, the write deadline only moves later. A listener with
// no write timeout keeps having none, so nothing the handler sets can end the
// request before the listener's own would have; one with a timeout gets
// at least now plus that timeout (it was armed no later than now) and at
// least the end of the upload window plus a step.
func TestStoragePutPreBodyWriteDeadlineNeverShortens(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 40 * time.Second
	defer func() { cdnWriteStep = old }()
	windowEnd := time.Now().Add(2 * time.Hour)
	timeout := 10 * time.Minute
	short := 100 * time.Millisecond
	cases := []struct {
		name      string
		timeout   *time.Duration
		windowEnd time.Time
		wantMin   time.Time // zero: no deadline set
	}{
		{"no listener", nil, windowEnd, time.Time{}},
		{"listener without a write timeout", new(time.Duration), windowEnd, time.Time{}},
		{"window end is later", &timeout, windowEnd, windowEnd.Add(cdnWriteStep)},
		{"window end is sooner than the timeout", &timeout, time.Now().Add(time.Second), time.Now().Add(timeout)},
		{"window already over", &short, time.Now().Add(-time.Hour), time.Now().Add(short)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &putDeadlineWriter{ResponseWriter: httptest.NewRecorder()}
			before := time.Now()
			extendStoragePutWrite(withPutServer(tc.timeout), http.NewResponseController(rec), tc.windowEnd)
			if tc.wantMin.IsZero() {
				if len(rec.calls) != 0 {
					t.Fatalf("deadline set to %v, want none", rec.calls)
				}
				return
			}
			if len(rec.calls) != 1 {
				t.Fatalf("%d deadline calls, want 1", len(rec.calls))
			}
			// The expected minimum was built a moment before the call.
			if rec.calls[0].Before(tc.wantMin.Add(-time.Since(before))) {
				t.Fatalf("deadline %v is earlier than %v", rec.calls[0], tc.wantMin)
			}
		})
	}
}

// The answer's deadline is a full step from the moment it is armed.
func TestStoragePutAnswerDeadlineIsOneStepFromNow(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 40 * time.Second
	defer func() { cdnWriteStep = old }()
	rec := &putDeadlineWriter{ResponseWriter: httptest.NewRecorder()}
	before := time.Now()
	armStoragePutAnswer(http.NewResponseController(rec))
	after := time.Now()
	if len(rec.calls) != 1 {
		t.Fatalf("%d deadline calls, want 1", len(rec.calls))
	}
	if got := rec.calls[0]; got.Before(before.Add(cdnWriteStep)) || got.After(after.Add(cdnWriteStep)) {
		t.Fatalf("answer deadline %v, want now + %v (between %v and %v)", got, cdnWriteStep, before.Add(cdnWriteStep), after.Add(cdnWriteStep))
	}
}

// uploadQuery issues an upload and returns the PUT's query string.
func uploadQuery(t *testing.T, f *storageUploadFixture, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60, "sha256": hex.EncodeToString(sum[:]),
	})
	uploadURL, _ := issued["uploadURL"].(string)
	if status != http.StatusOK || uploadURL == "" {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	parsed, err := url.Parse(uploadURL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.RawQuery
}

// putAnswer is a PUT's answer as read off a real socket.
type putAnswer struct {
	status, protoMajor int
	body               []byte
}

// putAnswerOver sends the upload and returns the whole answer, or the
// transport error, which includes a failure to read the answer to its end.
func putAnswerOver(client *http.Client, base, query string, data []byte) (putAnswer, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, base+"/put?"+query, bytes.NewReader(data))
	if err != nil {
		return putAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return putAnswer{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return putAnswer{}, err
	}
	return putAnswer{status: resp.StatusCode, protoMajor: resp.ProtoMajor, body: body}, nil
}

// putOver sends the upload and returns the status, or the transport error
// (a truncated answer is one). It also checks that the connection negotiated
// HTTP/wantMajor and that a 200 carries the complete success answer.
func putOver(t *testing.T, client *http.Client, base, query string, data []byte, wantMajor int) (int, error) {
	t.Helper()
	answer, err := putAnswerOver(client, base, query, data)
	if err != nil {
		return 0, err
	}
	if answer.protoMajor != wantMajor {
		t.Fatalf("protocol HTTP/%d, want HTTP/%d", answer.protoMajor, wantMajor)
	}
	if answer.status == http.StatusOK {
		requireStoragePutSuccess(t, answer.body)
	}
	return answer.status, nil
}

// requireStoragePutSuccess checks a PUT answer is exactly the success JSON.
func requireStoragePutSuccess(t *testing.T, body []byte) {
	t.Helper()
	if got := string(body); got != "{\"status\":\"success\"}\n" {
		t.Fatalf("PUT answer %q, want the complete success JSON", got)
	}
}

// protoMajor is the HTTP major version a gateway test case negotiates.
func protoMajor(http2 bool) int {
	if http2 {
		return 2
	}
	return 1
}

// slowAdvertFixture is an upload fixture whose advert takes delay, with its
// store clock set so that the reservation's whole window ends untilEnd from
// the wall clock.
func slowAdvertFixture(t *testing.T, delay, untilEnd time.Duration) *storageUploadFixture {
	t.Helper()
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			time.Sleep(delay)
			return next(ctx, tagged)
		}
	})
	// The window is the reservation's expiry plus the upload window, and the
	// expiry is one upload window after issue: it ends two windows after the
	// store's clock.
	window := time.Duration(f.store.Options().UploadWindowMinutes) * time.Minute
	f.clock.mu.Lock()
	f.clock.now = time.Now().Add(untilEnd - 2*window).Truncate(time.Millisecond)
	f.clock.mu.Unlock()
	return f
}

func requireWindowEnd(t *testing.T, f *storageUploadFixture, query string, untilEnd time.Duration) {
	t.Helper()
	values, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	res, ok := f.store.Reservation(values.Get("objectID"))
	if !ok {
		t.Fatal("no reservation for the issued upload")
	}
	end := res.Expires.Add(time.Duration(f.store.Options().UploadWindowMinutes) * time.Minute)
	if got := time.Until(end); got < untilEnd-time.Second || got > untilEnd+time.Second {
		t.Fatalf("window ends %v from now, want about %v", got, untilEnd)
	}
}

// A paid upload stored near the end of its window, on a listener with no
// write timeout, still gets its answer when the advert takes longer than what
// is left of the window plus a step. The answer's deadline is armed after the
// advert, not before the body.
func TestStoragePutAnswerSurvivesSlowAdvertOnPlainListener(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 200 * time.Millisecond
	defer func() { cdnWriteStep = old }()
	f := slowAdvertFixture(t, 2*time.Second, time.Second)
	data := bytes.Repeat([]byte("plain"), 1000)
	query := uploadQuery(t, f, data)
	requireWindowEnd(t, f, query, time.Second)

	ts := httptest.NewServer(f.srv.Handler())
	defer ts.Close()
	status, err := putOver(t, ts.Client(), ts.URL, query, data, 1)
	if err != nil {
		t.Fatalf("answer to a stored upload lost: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("PUT = %d, want 200", status)
	}
}

// The same on the gateway's TLS listener, over HTTP/1.1 and HTTP/2, when its
// write timeout is longer than what is left of the window: the deadline the
// handler sets while the body and the advert run is never earlier than the
// listener's own, so the stream is not cut under the advert.
func TestStoragePutAnswerSurvivesSlowAdvertThroughGateway(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 200 * time.Millisecond
	defer func() { cdnWriteStep = old }()
	for _, tc := range []struct {
		name  string
		http2 bool
	}{{"http1", false}, {"http2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := slowAdvertFixture(t, 1500*time.Millisecond, time.Second)
			data := bytes.Repeat([]byte("gateway"), 1000)
			query := uploadQuery(t, f, data)
			requireWindowEnd(t, f, query, time.Second)

			ts := httptest.NewUnstartedServer(&gateway.Router{API: f.srv.Handler(), APIHost: "api.example.org"})
			ts.EnableHTTP2 = tc.http2
			ts.Config.WriteTimeout = 5 * time.Second
			ts.StartTLS()
			defer ts.Close()
			transport := ts.Client().Transport.(*http.Transport).Clone()
			transport.ForceAttemptHTTP2 = tc.http2
			if !tc.http2 {
				transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}
			status, err := putOver(t, &http.Client{Transport: transport}, ts.URL, query, data, protoMajor(tc.http2))
			if err != nil {
				t.Fatalf("answer to a stored upload lost: %v", err)
			}
			if status != http.StatusOK {
				t.Fatalf("PUT = %d, want 200", status)
			}
		})
	}
}

// The fixture clock follows the wall clock, so a test that puts a deadline on
// a real connection from a reservation's times is not tied to a date, and a
// fast upload over a real socket works whatever the date the clock is set to.
func TestStorageFixtureClockFollowsWallClock(t *testing.T) {
	for _, skew := range []time.Duration{0, 400 * 24 * time.Hour, 5 * 365 * 24 * time.Hour} {
		storageTestAnchorSkew = skew
		f := newStorageUploadFixture(t)
		storageTestAnchorSkew = 0
		if got := time.Until(f.clock.Now()) - skew; got < -time.Minute || got > time.Minute {
			t.Fatalf("skew %v: fixture clock is %v from the wall clock, want it anchored on it", skew, got)
		}
		data := bytes.Repeat([]byte("dated"), 100)
		query := uploadQuery(t, f, data)
		ts := httptest.NewServer(f.srv.Handler())
		status, err := putOver(t, ts.Client(), ts.URL, query, data, 1)
		ts.Close()
		if err != nil || status != http.StatusOK {
			t.Fatalf("skew %v: PUT = %d, %v, want 200", skew, status, err)
		}
	}
}

// On a listener whose write timeout has run out by the time the advert returns
// (HTTP/1.1 enforces a write deadline only when it writes), the answer is still
// sent: its deadline is armed again after the advert, from the current time.
func TestStoragePutAnswerIsArmedAfterAdvert(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 200 * time.Millisecond
	defer func() { cdnWriteStep = old }()
	f := slowAdvertFixture(t, 2*time.Second, time.Second)
	data := bytes.Repeat([]byte("armed"), 1000)
	query := uploadQuery(t, f, data)
	requireWindowEnd(t, f, query, time.Second)

	ts := httptest.NewUnstartedServer(f.srv.Handler())
	ts.Config.WriteTimeout = 300 * time.Millisecond
	ts.Start()
	defer ts.Close()
	status, err := putOver(t, ts.Client(), ts.URL, query, data, 1)
	if err != nil {
		t.Fatalf("answer to a stored upload lost: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("PUT = %d, want 200", status)
	}
}

// On the gateway's TLS listener with a write timeout shorter than the advert,
// over HTTP/1.1 and HTTP/2, the paid answer is not cut and the file stays
// stored. The write deadline is cleared once the file is stored: on HTTP/2 the
// stream's own timer would otherwise reset the stream and cancel the request
// context under the advert, losing the answer.
func TestStoragePutAnswerSurvivesAdvertLongerThanListenerWriteTimeout(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 200 * time.Millisecond
	defer func() { cdnWriteStep = old }()
	for _, tc := range []struct {
		name  string
		http2 bool
	}{{"http1", false}, {"http2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := slowAdvertFixture(t, 2500*time.Millisecond, time.Second)
			data := bytes.Repeat([]byte("longadvert"), 1000)
			query := uploadQuery(t, f, data)
			requireWindowEnd(t, f, query, time.Second)

			ts := httptest.NewUnstartedServer(&gateway.Router{API: f.srv.Handler(), APIHost: "api.example.org"})
			ts.EnableHTTP2 = tc.http2
			ts.Config.WriteTimeout = 500 * time.Millisecond
			ts.StartTLS()
			defer ts.Close()
			transport := ts.Client().Transport.(*http.Transport).Clone()
			transport.ForceAttemptHTTP2 = tc.http2
			if !tc.http2 {
				transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}
			status, err := putOver(t, &http.Client{Transport: transport}, ts.URL, query, data, protoMajor(tc.http2))
			if err != nil {
				t.Fatalf("answer to a stored upload lost: %v", err)
			}
			if status != http.StatusOK {
				t.Fatalf("PUT = %d, want 200", status)
			}
			values, _ := url.ParseQuery(query)
			if _, found, err := f.store.Get(values.Get("objectID")); err != nil || !found {
				t.Fatalf("the paid file is not stored: found=%v err=%v", found, err)
			}
		})
	}
}

// The write deadline is cleared, not moved, once the file is stored.
func TestStoragePutClearsWriteDeadlineAfterStore(t *testing.T) {
	rec := &putDeadlineWriter{ResponseWriter: httptest.NewRecorder()}
	clearStoragePutWrite(http.NewResponseController(rec))
	if len(rec.calls) != 1 || !rec.calls[0].IsZero() {
		t.Fatalf("deadline calls %v, want one zero time", rec.calls)
	}
}

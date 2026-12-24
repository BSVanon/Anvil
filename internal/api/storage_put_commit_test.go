package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

// slowCommitFixture is an upload fixture whose store runs commitHook (when
// set) just before it commits a write, with its clock set so that the
// reservation's whole window ends untilEnd from the wall clock.
func slowCommitFixture(t *testing.T, commitHook *atomic.Pointer[func()], untilEnd time.Duration) *storageUploadFixture {
	t.Helper()
	f := newStorageUploadFixtureConfigured(t, nil, func(o *filestorage.Options) {
		o.BeforeCommit = func() {
			if hook := commitHook.Load(); hook != nil {
				(*hook)()
			}
		}
	})
	window := time.Duration(f.store.Options().UploadWindowMinutes) * time.Minute
	f.clock.mu.Lock()
	f.clock.now = time.Now().Add(untilEnd - 2*window).Truncate(time.Millisecond)
	f.clock.mu.Unlock()
	return f
}

// A commit that runs past the stream's write timer, a slow directory sync or
// record write after the last byte, still gets its answer over HTTP/2: the
// write deadline is cleared once the body has been read to its end, so the
// stream is not reset under the commit. A slow commit that fails gets its
// coded error the same way. HTTP/1.1 is unchanged.
func TestStoragePutAnswerSurvivesSlowCommit(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 200 * time.Millisecond
	defer func() { cdnWriteStep = old }()
	for _, proto := range []struct {
		name  string
		http2 bool
	}{{"http2", true}, {"http1", false}} {
		for _, tc := range []struct {
			name   string
			fail   bool
			status int
		}{{"stored", false, http.StatusOK}, {"failing", true, http.StatusGone}} {
			t.Run(proto.name+"/"+tc.name, func(t *testing.T) {
				var hook atomic.Pointer[func()]
				f := slowCommitFixture(t, &hook, time.Second)
				data := bytes.Repeat([]byte("slowcommit"), 1000)
				query := uploadQuery(t, f, data)
				requireWindowEnd(t, f, query, time.Second)
				slow := func() {
					// Past the pre-body deadline (the window end plus a step).
					time.Sleep(2500 * time.Millisecond)
					if tc.fail {
						// The commit now finds the window over and refuses.
						f.clock.Advance(3 * time.Duration(f.store.Options().UploadWindowMinutes) * time.Minute)
					}
				}
				hook.Store(&slow)

				ts := httptest.NewUnstartedServer(&gateway.Router{API: f.srv.Handler(), APIHost: "api.example.org"})
				ts.EnableHTTP2 = proto.http2
				ts.Config.WriteTimeout = 500 * time.Millisecond
				ts.StartTLS()
				defer ts.Close()
				transport := ts.Client().Transport.(*http.Transport).Clone()
				transport.ForceAttemptHTTP2 = proto.http2
				if !proto.http2 {
					transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
				}
				answer, err := putAnswerOver(&http.Client{Transport: transport}, ts.URL, query, data)
				if err != nil {
					t.Fatalf("answer lost under a slow commit: %v", err)
				}
				if answer.protoMajor != protoMajor(proto.http2) {
					t.Fatalf("protocol HTTP/%d, want HTTP/%d", answer.protoMajor, protoMajor(proto.http2))
				}
				if answer.status != tc.status {
					t.Fatalf("PUT = %d %s, want %d", answer.status, answer.body, tc.status)
				}
				if !tc.fail {
					requireStoragePutSuccess(t, answer.body)
					return
				}
				var coded codedError
				if err := json.Unmarshal(answer.body, &coded); err != nil || coded.Status != "error" ||
					coded.Code != "ERR_UPLOAD_EXPIRED" || coded.Description != "The upload authorization has expired." {
					t.Fatalf("PUT answer %q (%v), want the complete ERR_UPLOAD_EXPIRED error", answer.body, err)
				}
			})
		}
	}
}

// putDeadlineLog records, in order, the write deadlines the PUT handler sets
// and the moment the store commits.
type putDeadlineLog struct {
	http.ResponseWriter
	mu     sync.Mutex
	events []putDeadlineEvent
}

type putDeadlineEvent struct {
	commit   bool
	deadline time.Time
}

func (p *putDeadlineLog) SetWriteDeadline(t time.Time) error {
	p.mu.Lock()
	p.events = append(p.events, putDeadlineEvent{deadline: t})
	p.mu.Unlock()
	return nil
}

func (p *putDeadlineLog) SetReadDeadline(time.Time) error { return nil }

func (p *putDeadlineLog) committed() {
	p.mu.Lock()
	p.events = append(p.events, putDeadlineEvent{commit: true})
	p.mu.Unlock()
}

// The write deadlines the real handler sets, in order, on both exits. On a
// listener with a write timeout: the pre-body extension, cleared at the end of
// the body (before the commit), then the answer armed one step from now. A
// Put error after the body has the same clear and its own re-arm. Removing
// either re-arm, or clearing after the commit, changes the sequence.
func TestStoragePutDeadlineSequenceThroughHandler(t *testing.T) {
	old := cdnWriteStep
	cdnWriteStep = 40 * time.Second
	defer func() { cdnWriteStep = old }()
	for _, tc := range []struct {
		name   string
		body   func([]byte) []byte
		status int
		commit bool
	}{
		{"stored", func(b []byte) []byte { return b }, http.StatusOK, true},
		{"put error", func(b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) }, http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hook atomic.Pointer[func()]
			f := slowCommitFixture(t, &hook, 2*time.Hour)
			data := bytes.Repeat([]byte("sequence"), 100)
			query := uploadQuery(t, f, data)
			rec := &putDeadlineLog{ResponseWriter: httptest.NewRecorder()}
			mark := rec.committed
			hook.Store(&mark)
			timeout := 10 * time.Minute
			req := httptest.NewRequest(http.MethodPut, "/put?"+query, bytes.NewReader(tc.body(data)))
			req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, &http.Server{WriteTimeout: timeout}))
			req.Header.Set("Content-Type", "application/octet-stream")
			before := time.Now()
			f.srv.Handler().ServeHTTP(rec, req)
			after := time.Now()
			if code := rec.ResponseWriter.(*httptest.ResponseRecorder).Code; code != tc.status {
				t.Fatalf("PUT = %d, want %d", code, tc.status)
			}
			events := rec.events
			want := 3
			if tc.commit {
				want = 4
			}
			if len(events) != want {
				t.Fatalf("events %+v, want %d", events, want)
			}
			if e := events[0]; e.commit || e.deadline.Before(before.Add(timeout)) {
				t.Errorf("first event %+v, want the pre-body extension past now + %v", e, timeout)
			}
			if e := events[1]; e.commit || !e.deadline.IsZero() {
				t.Errorf("second event %+v, want the deadline cleared at the end of the body", e)
			}
			if tc.commit && !events[2].commit {
				t.Errorf("third event %+v, want the commit after the clear", events[2])
			}
			last := events[len(events)-1]
			if last.commit || last.deadline.Before(before.Add(cdnWriteStep)) || last.deadline.After(after.Add(cdnWriteStep)) {
				t.Errorf("last event %+v, want the answer armed one step from now", last)
			}
		})
	}
}

package sidecar

import (
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForwardCapturesSecretAtAdmission(t *testing.T) {
	received := make(chan *http.Request, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			received <- r
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	r, entry := healthyGeneration(t, upstream.URL)
	old, ok := r.secrets.Secret(entry.Name)
	if !ok {
		t.Fatal("missing initial secret")
	}
	body := newGenerationUpload()
	done := forwardGeneration(t, r, entry, body)
	defer body.unblock()
	awaitGenerationUpload(t, body)
	newSecret, err := r.secrets.Rotate(entry.Name)
	if err != nil || newSecret == old {
		t.Fatal("could not rotate secret while request was uploading")
	}
	body.unblock()
	if failure := <-done; failure != nil {
		t.Fatalf("forward failed: %+v", failure)
	}
	got := <-received
	timestamp, err := strconv.ParseInt(got.Header.Get(HeaderTimestamp), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	fields := Fields{
		Method: got.Method, Path: got.URL.EscapedPath(), RawQuery: got.URL.RawQuery,
		Caller: Caller{IdentityKey: "unknown"}, RequestID: got.Header.Get(HeaderRequestID),
		Timestamp: timestamp, BodySHA256: sha256.Sum256([]byte("payload")),
	}
	signature := got.Header.Get(HeaderSignature)
	if !Verify(old, fields, signature, time.Now(), 0) || Verify(newSecret, fields, signature, time.Now(), 0) {
		t.Fatal("request was not signed with the secret captured at admission")
	}
}

func TestRetiredGenerationCannotForwardAfterUpload(t *testing.T) {
	for _, action := range []string{"set", "remove and re-add"} {
		t.Run(action, func(t *testing.T) {
			var connections atomic.Int32
			makeUpstream := func() *httptest.Server {
				s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/health" {
						t.Error("retired request reached an upstream")
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateNew {
						connections.Add(1)
					}
				}
				s.Start()
				t.Cleanup(s.Close)
				return s
			}
			old, next := makeUpstream(), makeUpstream()
			r, entry := healthyGeneration(t, old.URL)
			before := connections.Load()
			body := newGenerationUpload()
			done := forwardGeneration(t, r, entry, body)
			defer body.unblock()
			awaitGenerationUpload(t, body)
			if action == "set" {
				replacement := entry
				replacement.Upstream = next.URL
				if err := r.Set(replacement); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := r.Remove(entry.Name); err != nil {
					t.Fatal(err)
				}
				if err := r.Add(entry); err != nil {
					t.Fatal(err)
				}
			}
			if got, ok := r.Get(entry.Name); !ok || got.revision == entry.revision {
				t.Fatal("replacement reused retired generation")
			}
			body.unblock()
			if failure := <-done; failure == nil {
				t.Fatal("retired request succeeded")
			}
			if got := connections.Load(); got != before {
				t.Fatalf("retired request opened %d upstream connections", got-before)
			}
		})
	}
}

func healthyGeneration(t *testing.T, upstream string) (*Registry, Entry) {
	t.Helper()
	r := New(t.TempDir(), nil)
	if err := r.Add(DefaultEntry("x", upstream)); err != nil {
		t.Fatal(err)
	}
	r.probe(t.Context(), r.services["x"])
	entry, _ := r.Get("x")
	if !r.Healthy("x") {
		t.Fatal("fixture is unhealthy")
	}
	return r, entry
}

type generationUpload struct {
	reader         *strings.Reader
	started, allow chan struct{}
}

func newGenerationUpload() *generationUpload {
	return &generationUpload{strings.NewReader("payload"), make(chan struct{}), make(chan struct{})}
}

func (u *generationUpload) Read(p []byte) (int, error) {
	if u.reader.Len() == 7 {
		close(u.started)
		<-u.allow
	}
	return u.reader.Read(p)
}

func (u *generationUpload) unblock() {
	select {
	case <-u.allow:
	default:
		close(u.allow)
	}
}

func forwardGeneration(t *testing.T, r *Registry, entry Entry, body io.Reader) <-chan *Failure {
	t.Helper()
	done := make(chan *Failure, 1)
	go func() {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "/svc/x", body)
		done <- r.Forward(httptest.NewRecorder(), req, entry, Caller{IdentityKey: "unknown"})
	}()
	return done
}

func awaitGenerationUpload(t *testing.T, body *generationUpload) {
	t.Helper()
	select {
	case <-body.started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach the upload stage")
	}
}

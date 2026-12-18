package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

func TestSidecarForwardBounds(t *testing.T) {
	for _, tc := range []struct {
		name, code    string
		want          int
		handler       http.HandlerFunc
		chunked       bool
		body          string
		closeUpstream bool
	}{
		{"known request length", "ERR_SIDECAR_BODY_TOO_LARGE", 413, nil, false, "12345", false},
		{"chunked request", "ERR_SIDECAR_BODY_TOO_LARGE", 413, nil, true, "12345", false},
		{"known response length", "ERR_SIDECAR_UNAVAILABLE", 502, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", "private")
			io.WriteString(w, "12345")
		}, false, "", false},
		{"chunked response", "ERR_SIDECAR_UNAVAILABLE", 502, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", "private")
			w.(http.Flusher).Flush()
			io.WriteString(w, "12345")
		}, false, "", false},
		{"truncated response", "ERR_SIDECAR_UNAVAILABLE", 502, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "4")
			io.WriteString(w, "12")
		}, false, "", false},
		{"timeout awaiting headers", "ERR_SIDECAR_TIMEOUT", 504, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, false, "", false},
		{"timeout buffering response", "ERR_SIDECAR_TIMEOUT", 504, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "12")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, false, "", false},
		{"upstream refused", "ERR_SIDECAR_UNAVAILABLE", 502, nil, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, upstream, forwarded := sidecarFixture(t, func(w http.ResponseWriter, req *http.Request) {
				if tc.handler != nil {
					tc.handler(w, req)
				}
			}, func(e *sidecar.Entry) {
				e.MaxBodyBytes, e.MaxResponseBytes, e.TimeoutSecs = 4, 4, 1
			})
			if tc.closeUpstream {
				upstream.Close()
			}
			req := httptest.NewRequest("POST", "/svc/x", strings.NewReader(tc.body))
			if tc.chunked {
				req.ContentLength = -1
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			assertSidecarError(t, w, tc.want, tc.code, upstream.URL)
			if tc.want == 413 && forwarded.Load() != 0 {
				t.Fatal("over-limit request dialed upstream")
			}
		})
	}
}

func TestSidecarConcurrencyLimit(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv, _, upstream, forwarded := sidecarFixture(t, func(w http.ResponseWriter, req *http.Request) {
		close(started)
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}, func(e *sidecar.Entry) { e.MaxConcurrent = 1 })
	done := make(chan struct{})
	defer func() {
		close(release)
		<-done
	}()
	go func() {
		defer close(done)
		srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/svc/x", nil))
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not reach the sidecar")
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/svc/x", nil))
	assertSidecarError(t, w, 503, "ERR_SIDECAR_BUSY", upstream.URL)
	if w.Header().Get("Retry-After") != "1" || forwarded.Load() != 1 {
		t.Fatalf("busy response headers = %v, requests forwarded = %d", w.Header(), forwarded.Load())
	}
}

func TestSidecarTimeoutReadingRequest(t *testing.T) {
	handler, _, upstream, forwarded := sidecarFixture(t, func(w http.ResponseWriter, req *http.Request) {
		t.Error("stalled request forwarded")
	}, func(e *sidecar.Entry) { e.TimeoutSecs = 1 })
	api := httptest.NewServer(handler)
	defer api.Close()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(t.Context(), "POST", api.URL+"/svc/x", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 4
	client := api.Client()
	client.Timeout = 4 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	rec.WriteHeader(resp.StatusCode)
	rec.Body.Write(body)
	assertSidecarError(t, rec, 504, "ERR_SIDECAR_TIMEOUT", upstream.URL)
	if forwarded.Load() != 0 {
		t.Fatal("timed-out request dialed upstream")
	}
}

func assertSidecarError(t *testing.T, w *httptest.ResponseRecorder, status int, code, upstream string) {
	t.Helper()
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != status || !strings.Contains(w.Body.String(), `"code":"`+code+`"`) ||
		strings.Contains(w.Body.String(), u.Hostname()) || strings.Contains(w.Body.String(), u.Host) ||
		strings.Contains(w.Body.String(), "12345") || w.Header().Get("ETag") != "" {
		t.Fatalf("error response = %d %v %q, want %d %s", w.Code, w.Header(), w.Body, status, code)
	}
}

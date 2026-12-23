package goodneighbour

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

type recordingServer struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newRecordingServer(t *testing.T, status func(path string) int) *recordingServer {
	t.Helper()
	r := &recordingServer{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.paths = append(r.paths, req.Method+" "+req.URL.Path)
		r.mu.Unlock()
		w.WriteHeader(status(req.URL.Path))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *recordingServer) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...)
}

func TestProbeMakesOneGETAndReportsTheStatus(t *testing.T) {
	server := newRecordingServer(t, func(path string) int {
		if path == "/bad" {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	h := Heartbeat{Client: server.Client()}
	for _, probe := range []struct {
		path string
		want int
	}{{"/ping", 200}, {"/bad", 500}} {
		status, err := h.Probe(context.Background(), server.URL+probe.path)
		if err != nil || status != probe.want {
			t.Fatalf("Probe(%s) = %d, %v", probe.path, status, err)
		}
	}
	if got := server.seen(); len(got) != 2 || got[0] != "GET /ping" || got[1] != "GET /bad" {
		t.Fatalf("requests = %v", got)
	}
	if _, err := h.Probe(context.Background(), "http://127.0.0.1:1/never"); err == nil {
		t.Fatal("a refused connection reported no error")
	}
}

// The fail test is one GET to the fail URL, then one ping only while healthy.
func TestProbeFailPingsAfterwardsOnlyWhenHealthy(t *testing.T) {
	for name, tc := range map[string]struct {
		healthy func() bool
		want    []string
	}{
		"healthy":     {func() bool { return true }, []string{"GET /fail", "GET /ping"}},
		"no function": {nil, []string{"GET /fail", "GET /ping"}},
		"not healthy": {func() bool { return false }, []string{"GET /fail"}},
	} {
		t.Run(name, func(t *testing.T) {
			server := newRecordingServer(t, func(path string) int {
				if path == "/fail" {
					return http.StatusAccepted
				}
				return http.StatusOK
			})
			h := Heartbeat{PingURL: server.URL + "/ping", FailURL: server.URL + "/fail", Healthy: tc.healthy, Client: server.Client()}
			status, err := h.ProbeFail(context.Background())
			if err != nil || status != http.StatusAccepted {
				t.Fatalf("ProbeFail = %d, %v: the answer is the fail request's", status, err)
			}
			if got := server.seen(); len(got) != len(tc.want) || (len(got) > 1 && got[1] != tc.want[1]) || got[0] != tc.want[0] {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
		})
	}
	server := newRecordingServer(t, func(string) int { return 200 })
	if _, err := (Heartbeat{FailURL: server.URL + "/fail", Client: server.Client()}).ProbeFail(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := server.seen(); len(got) != 1 {
		t.Fatalf("with no ping URL: %v", got)
	}
}

package content

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestScopedSequenceUpstreamFailureMatchesRefusal(t *testing.T) {
	origin := strings.Repeat("a", 64) + "_0"
	for _, failure := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"inscription fetch", nil, http.StatusBadGateway, "fetch failed"},
		{"version lookup", errors.New("store unavailable"), http.StatusBadGateway, "version lookup failed"},
		{"pinned current", ErrCurrentVersionUnavailable, http.StatusServiceUnavailable, "pinned version unavailable"},
	} {
		for _, form := range []struct {
			name      string
			target    string
			directory bool
		}{
			{"query", "/content/" + origin + "?seq=-1", false},
			{"suffix", "/content/" + origin + ":-1", false},
			{"directory query", "/content/" + origin + "/?seq=-1", true},
			{"directory suffix", "/content/" + origin + ":-1/", true},
		} {
			if form.directory && failure.err == nil {
				continue // Directory map fetching is exercised through the gateway.
			}
			t.Run(failure.name+"/"+form.name, func(t *testing.T) {
				n := newGateNode(t)
				resolver := &fakeVersions{versions: map[string][]string{origin: {origin}}, err: failure.err}
				n.s.SetVersions(resolver, time.Minute)
				n.mux.HandleFunc("GET /content/{origin}/{path...}", func(w http.ResponseWriter, r *http.Request) {
					if _, ok := n.s.ResolveDirectoryPointer(w, r, r.PathValue("origin")); ok {
						t.Error("unexpected successful directory resolution")
					}
				})
				all := httptest.NewRecorder()
				http.Error(all, failure.message, failure.status)
				sameReply(t, "all mode", n.get(form.target), all)

				n.s.SetServePolicy(ServeScoped, &gateIndex{})
				refusal := httptest.NewRecorder()
				http.Error(refusal, ErrNotTracked.Error(), http.StatusNotFound)
				sameReply(t, "scope refusal", n.get(form.target), refusal)
				n.s.SetServePolicy(ServeScoped, &gateIndex{origins: map[string]bool{origin: true}})
				sameReply(t, "admitted failure", n.get(form.target), refusal)
				if got := n.s.ServeStatus()["refused"]; got != int64(1) {
					t.Errorf("refused = %v, want 1", got)
				}
			})
		}
	}
}

package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/stretchr/testify/require"
)

func TestCompleteLookupSidecarRetryAdvice(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run("busy="+strconv.FormatBool(busy), func(t *testing.T) {
			srv, bind, setGuard := legacyLookupFixtures(t)
			entered, release := make(chan struct{}), make(chan struct{})
			bind(func(w http.ResponseWriter, r *http.Request) {
				if busy {
					close(entered)
					<-release
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			query := legacyLookupQuestion(goldenDeclaredService, `{"list":"all"}`)
			retry := "3"
			if busy {
				setGuard(routeguard.New(routeguard.MemoryBudget, 1, 1, routeguard.Wait))
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- completeRoutePost(srv, "/lookup", query, nil) }()
				defer func() { close(release); <-done }()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("sidecar did not receive first request")
				}
				retry = strconv.Itoa(routeguard.RetryAfterSeconds)
			}
			for _, path := range []string{"/lookup", "/overlay/query"} {
				for _, opted := range []bool{false, true} {
					t.Run(path+"/opted="+strconv.FormatBool(opted), func(t *testing.T) {
						var headers map[string][]string
						if opted {
							headers = map[string][]string{"X-Overlay-Want-Complete": {"1"}}
						}
						w := completeRoutePost(srv, path, query, headers)
						require.Equal(t, http.StatusServiceUnavailable, w.Code)
						require.Equal(t, retry, w.Header().Get("Retry-After"))
					})
				}
			}
		})
	}
}

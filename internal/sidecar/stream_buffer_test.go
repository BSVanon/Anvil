package sidecar

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSidecarPaidUploadDoesNotOccupyStreamSlots(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		timeout    int
		stopUpload func(*testing.T, *Registry)
	}{
		{"body timeout", 1, func(*testing.T, *Registry) {}},
		{"retirement", 15, func(t *testing.T, reg *Registry) { require.NoError(t, reg.Remove("x")) }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			reg := New(t.TempDir(), nil)
			e := DefaultEntry("x", "http://127.0.0.1:1")
			e.Auth, e.PriceSats, e.TimeoutSecs = "none", 7, scenario.timeout
			e.Stream, e.MaxStreams = StreamResponse, 1
			require.NoError(t, reg.Add(e))
			reg.services[e.Name].status.Healthy = true
			entry, ok := reg.Get(e.Name)
			require.True(t, ok)

			done := make(chan *Failure, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				res, failure := reg.ReservePayment(req, entry)
				if failure == nil {
					_, failure = res.BufferBody(w, req)
					res.Release()
				}
				done <- failure
			}))
			defer server.Close()
			conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), time.Second)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(4*time.Second)))
			_, err = fmt.Fprint(conn, "POST /svc/x/ HTTP/1.1\r\nHost: node\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
			require.NoError(t, err)
			interim, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusContinue, interim.StatusCode, "body buffering has started")
			require.NoError(t, interim.Body.Close())
			_, err = fmt.Fprint(conn, "a")
			require.NoError(t, err)
			reg.mu.RLock()
			total, perEntry := reg.streams.total, reg.streams.names[e.Name]
			reg.mu.RUnlock()
			require.Zero(t, total, "the stalled upload occupied a node stream slot")
			require.Zero(t, perEntry, "the stalled upload occupied an entry stream slot")

			scenario.stopUpload(t, reg)
			select {
			case failure := <-done:
				require.NotNil(t, failure)
				require.Equal(t, http.StatusGatewayTimeout, failure.Status)
				reg.mu.RLock()
				total, perEntry = reg.streams.total, reg.streams.names[e.Name]
				inFlight := reg.inFlight[e.Name]
				reg.mu.RUnlock()
				require.Zero(t, total)
				require.Zero(t, perEntry)
				require.Zero(t, inFlight)
			case <-time.After(3 * time.Second):
				t.Fatal("buffering did not release admission within its deadline")
			}
		})
	}
}

package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarSlowReaderReleasesSlot(t *testing.T) {
	const size = 16 << 20
	handler, _, _, _ := sidecarFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write(make([]byte, size-1))
	}, func(e *sidecar.Entry) {
		e.MaxConcurrent, e.TimeoutSecs, e.MaxResponseBytes = 1, 2, size
	})
	done, closed := make(chan struct{}), make(chan struct{})
	var closeOnce sync.Once
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/svc/x/large" {
			defer close(done)
		}
		handler.ServeHTTP(w, r)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closeOnce.Do(func() { close(closed) })
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	conn := connectSidecarTest(t, server)
	require.NoError(t, conn.SetReadBuffer(4096))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(4*time.Second)))
	start := time.Now()
	_, err := io.WriteString(conn, "GET /svc/x/large HTTP/1.1\r\nHost: example.test\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1", resp.Proto)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.EqualValues(t, size-1, resp.ContentLength)
	require.Empty(t, resp.TransferEncoding)
	select {
	case <-done:
		t.Fatal("handler returned before the client stalled")
	default:
	}
	waitSidecarSignal(t, closed, time.Until(start.Add(7*time.Second)), "slow reader kept the server connection open")
	require.GreaterOrEqual(t, time.Since(start), 4*time.Second, "write deadline omitted the write floor")
	assertSidecarSlotReusable(t, server)
}

func TestSidecarDisconnectReleasesSlot(t *testing.T) {
	for _, stage := range []string{"upload", "upstream"} {
		t.Run(stage, func(t *testing.T) {
			started, done, upstreamDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			handler, _, _, forwarded := sidecarFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/short" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if stage == "upload" {
					t.Error("partial upload reached upstream")
					return
				}
				close(started)
				<-r.Context().Done()
				close(upstreamDone)
			}, func(e *sidecar.Entry) { e.MaxConcurrent, e.TimeoutSecs = 1, 20 })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/svc/x" {
					defer close(done)
					if stage == "upload" {
						r.Body = &observedSidecarUpload{ReadCloser: r.Body, started: started}
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			conn := connectSidecarTest(t, server)
			request := "GET /svc/x HTTP/1.1\r\nHost: example.test\r\n\r\n"
			if stage == "upload" {
				request = "POST /svc/x HTTP/1.1\r\nHost: example.test\r\nContent-Length: 4\r\n\r\nx"
			}
			_, err := io.WriteString(conn, request)
			require.NoError(t, err)
			waitSidecarSignal(t, started, 3*time.Second, "request did not reach "+stage)
			require.NoError(t, conn.Close())
			waitSidecarSignal(t, done, 3*time.Second, "disconnected request kept the slot")
			if stage == "upstream" {
				waitSidecarSignal(t, upstreamDone, 3*time.Second, "upstream work was not cancelled")
			} else {
				require.Zero(t, forwarded.Load())
			}
			assertSidecarSlotReusable(t, server)
		})
	}
}

type observedSidecarUpload struct {
	io.ReadCloser
	started chan struct{}
	once    sync.Once
}

func (r *observedSidecarUpload) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	return r.ReadCloser.Read(p)
}

func connectSidecarTest(t *testing.T, server *httptest.Server) *net.TCPConn {
	t.Helper()
	conn, err := net.DialTCP("tcp", nil, server.Listener.Addr().(*net.TCPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func waitSidecarSignal(t *testing.T, ch <-chan struct{}, wait time.Duration, message string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(wait):
		t.Fatal(message)
	}
}

func assertSidecarSlotReusable(t *testing.T, server *httptest.Server) {
	t.Helper()
	client := server.Client()
	client.Timeout = 3 * time.Second
	resp, err := client.Get(server.URL + "/svc/x/short")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

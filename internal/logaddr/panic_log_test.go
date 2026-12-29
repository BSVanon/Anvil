package logaddr

import (
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPPanicLogKeepsFramesAndWithholdsValue(t *testing.T) {
	const sentinel = "client_private_panic_value"
	for _, mode := range []Mode{Off, Prefix, Full} {
		for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
			t.Run(mode.String()+"/"+proto, func(t *testing.T) {
				out := captureHTTPErrorLog(t)
				SetMode(mode)
				called := make(chan string, 1)
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					called <- r.Proto
					panic("first " + sentinel + "\ngoroutine 7 [running]:\nsecond " + sentinel)
				}))
				server.Config.ErrorLog = ErrorLog()
				if proto == "HTTP/2.0" {
					server.EnableHTTP2 = true
					server.StartTLS()
				} else {
					server.Start()
				}
				defer server.Close()
				client := server.Client()
				client.Timeout = 5 * time.Second
				resp, err := client.Get(server.URL)
				if resp != nil {
					resp.Body.Close()
				}
				if err == nil {
					t.Fatal("panicking handler returned a response")
				}
				got := awaitHTTPErrorLog(t, out)
				select {
				case actual := <-called:
					if actual != proto {
						t.Fatalf("handler used %s, want %s", actual, proto)
					}
				default:
					t.Fatal("client did not reach the handler")
				}
				if !strings.HasPrefix(got, "http: panic serving: value withheld\ngoroutine ") ||
					!strings.Contains(got, "net/http.") || !strings.Contains(got, "panic_log_test.go:") ||
					strings.Contains(got, sentinel) {
					t.Fatalf("unexpected panic log: %q", got)
				}
			})
		}
	}
}

type httpErrorCapture chan string

func (c httpErrorCapture) Write(p []byte) (int, error) {
	select {
	case c <- string(p):
	default:
	}
	return len(p), nil
}

func captureHTTPErrorLog(t *testing.T) httpErrorCapture {
	t.Helper()
	out := make(httpErrorCapture, 4)
	old, flags, prefix := log.Writer(), log.Flags(), log.Prefix()
	mode := Current()
	log.SetOutput(out)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(old)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
		SetMode(mode)
	})
	return out
}

func awaitHTTPErrorLog(t *testing.T, out httpErrorCapture) string {
	t.Helper()
	select {
	case got := <-out:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the HTTP error log")
		return ""
	}
}

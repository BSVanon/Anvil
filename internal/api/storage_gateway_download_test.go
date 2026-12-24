package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/storage"
)

// A stored file larger than one listener write timeout, read slowly but
// steadily through the gateway's router, arrives whole over both HTTP/1.1
// and HTTP/2 (the gateway's TLS listener negotiates either): the download
// route extends the deadline the listener set, whatever sits between them.
func TestGatewayRoutedDownloadOutlivesListenerWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		http2 bool
	}{{"http1", false}, {"http2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			setCDNDeadlineBounds(t, 2*time.Second, time.Minute, 1, time.Hour)
			const size = 12 << 20
			store, _ := newStorageTestStore(t, func(o *storage.Options) {
				o.MaxBytes, o.MaxObjectBytes = 4*size, 2*size
			})
			srv := testServer(t)
			srv.SetStorage(store, store.Options())
			data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
			obj := putStorageFile(t, store, "02aa", "application/octet-stream", data, 60)

			router := &gateway.Router{API: srv.Handler(), APIHost: "api.example.org"}
			ts := httptest.NewUnstartedServer(router)
			ts.EnableHTTP2 = tc.http2
			ts.Config.WriteTimeout = 300 * time.Millisecond
			ts.StartTLS()
			defer ts.Close()
			transport := ts.Client().Transport.(*http.Transport).Clone()
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if tcp, ok := conn.(*net.TCPConn); ok {
					_ = tcp.SetReadBuffer(32 << 10) // keep the sender blocked so the timeout matters
				}
				return conn, err
			}
			transport.ForceAttemptHTTP2 = tc.http2
			if !tc.http2 {
				transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}
			client := &http.Client{Transport: transport}
			resp, err := client.Get(ts.URL + "/cdn/" + obj.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if want := map[bool]int{false: 1, true: 2}[tc.http2]; resp.ProtoMajor != want {
				t.Fatalf("protocol HTTP/%d, want HTTP/%d", resp.ProtoMajor, want)
			}
			buf := make([]byte, 512<<10)
			var total, sinceNap int
			started := time.Now()
			for {
				n, err := resp.Body.Read(buf)
				total += n
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("download cut after %d of %d bytes (%v in): %v", total, size, time.Since(started), err)
				}
				sinceNap += n
				if sinceNap >= 512<<10 {
					sinceNap = 0
					time.Sleep(50 * time.Millisecond)
				}
			}
			if total != size {
				t.Fatalf("got %d bytes, want %d", total, size)
			}
			if time.Since(started) < 2*ts.Config.WriteTimeout {
				t.Fatalf("download took %v, shorter than the write timeout allows: the test proves nothing", time.Since(started))
			}
		})
	}
}

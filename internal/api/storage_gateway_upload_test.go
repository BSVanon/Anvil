package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
)

// A paid upload that takes longer than the listener's write timeout to send
// still gets its answer: the listener arms that timeout when the request
// arrives, long before the body is in, so the PUT handler gives it room for
// the whole upload window and a fresh step for the answer. Over both
// HTTP/1.1 and HTTP/2, which the gateway's TLS listener negotiates.
func TestGatewayRoutedUploadOutlivesListenerWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		http2 bool
	}{{"http1", false}, {"http2", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStorageUploadFixture(t)
			data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
			sum := sha256.Sum256(data)
			status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/upload", map[string]any{
				"fileSize": len(data), "retentionPeriod": 60, "sha256": hex.EncodeToString(sum[:]),
			})
			uploadURL, _ := issued["uploadURL"].(string)
			if status != http.StatusOK || uploadURL == "" {
				t.Fatalf("upload issue = %d %#v", status, issued)
			}
			parsed, err := url.Parse(uploadURL)
			if err != nil {
				t.Fatal(err)
			}

			router := &gateway.Router{API: f.srv.Handler(), APIHost: "api.example.org"}
			ts := httptest.NewUnstartedServer(router)
			ts.EnableHTTP2 = tc.http2
			ts.Config.WriteTimeout = 300 * time.Millisecond
			ts.StartTLS()
			defer ts.Close()
			transport := ts.Client().Transport.(*http.Transport).Clone()
			transport.ForceAttemptHTTP2 = tc.http2
			if !tc.http2 {
				transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}

			// The body arrives over about three write timeouts.
			pr, pw := io.Pipe()
			go func() {
				const parts = 8
				step := len(data) / parts
				for i := 0; i < parts; i++ {
					if _, err := pw.Write(data[i*step : (i+1)*step]); err != nil {
						return
					}
					time.Sleep(110 * time.Millisecond)
				}
				pw.Close()
			}()
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, ts.URL+"/put?"+parsed.RawQuery, pr)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = int64(len(data))
			req.Header.Set("Content-Type", "application/octet-stream")
			started := time.Now()
			resp, err := (&http.Client{Transport: transport}).Do(req)
			if err != nil {
				t.Fatalf("upload cut after %v: %v", time.Since(started), err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("answer cut while reading it: %v (read %q)", err, body)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("PUT = %d %s", resp.StatusCode, body)
			}
			requireStoragePutSuccess(t, body)
			if time.Since(started) < 2*ts.Config.WriteTimeout {
				t.Fatalf("upload took %v, shorter than the write timeout allows: the test proves nothing", time.Since(started))
			}
			if want := map[bool]int{false: 1, true: 2}[tc.http2]; resp.ProtoMajor != want {
				t.Fatalf("protocol HTTP/%d, want HTTP/%d", resp.ProtoMajor, want)
			}
		})
	}
}

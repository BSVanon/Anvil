package api

import (
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func sdk411VectorOf(t *testing.T, id, transport string) sdk411Vector {
	t.Helper()
	for _, v := range readSDK411Corpus(t).Vectors {
		if v.ID == id && v.Transport == transport {
			return v
		}
	}
	t.Fatalf("no corpus vector %s/%s", id, transport)
	return sdk411Vector{}
}

var sdk411OptedRoutes = []string{"broadcast-raw", "data-envelope"}

// A payment JSON of exactly 4,194,304 bytes (SDK 4.1.1's default
// maxPaymentBytes) settles on each opted-in route. One byte more is refused
// with 431 ERR_MALFORMED_PAYMENT before any settlement: no wallet insertion,
// and the prefix stays issued, so the same SDK call never reaches sendWith
// (its own limit refuses the larger payment first).
func TestMultipartPaymentAtLimitOnOptedRoutes(t *testing.T) {
	f, node := newSDK411Fixture(t)
	for _, id := range sdk411OptedRoutes {
		t.Run(id, func(t *testing.T) {
			v := sdk411VectorOf(t, id, "multipart")
			customer := payingClient(t, brc105BuiltValid)
			customer.extra = []paidOut{{script: "006a" + strings.Repeat("00", 3<<20-4096)}}
			client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
			offer := client.send(v.Steps[0])
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
			require.Greater(t, len(payment), brc105RecoveryMaxBytes)
			require.LessOrEqual(t, len(payment), maxBRC105MultipartPaymentBytes)
			before := node.inserted.Load()

			over := payment + strings.Repeat(" ", maxBRC105MultipartPaymentBytes+1-len(payment))
			refused := client.send(v.Steps[1].withPayment(t, *v.Payment, over))
			require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, refused.status, refused.body)
			require.Contains(t, refused.body, "ERR_MALFORMED_PAYMENT")
			require.Equal(t, before, node.inserted.Load())

			exact := payment + strings.Repeat(" ", maxBRC105MultipartPaymentBytes-len(payment))
			require.Len(t, exact, 4194304)
			retry := v.Steps[1].withPayment(t, *v.Payment, exact)
			// An uncertain first insertion leaves the large record for the retry:
			// its versioned binding gets the multipart read bound.
			node.failNext.Store(true)
			pending := client.send(retry)
			require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
			require.Contains(t, pending.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
			settled := client.send(retry)
			require.Equal(t, http.StatusOK, settled.status, settled.body)
			require.Equal(t, before+1, node.inserted.Load())
		})
	}
}

// No offer is issued on an opted-in route while its payment could not be
// recorded: the recovery store full, its directory read-only, or replaced by a
// file. The answer is 503 ERR_PAYMENT_RECORDING with Retry-After and no prefix.
func TestMultipartRoutesNeverQuoteWhenRecoveryCannotRecord(t *testing.T) {
	for _, condition := range []string{"full", "read-only", "file", "ready"} {
		t.Run(condition, func(t *testing.T) {
			f, _ := newSDK411Fixture(t)
			recovery := f.srv.paymentGate.brc105.recovery
			switch condition {
			case "full":
				recovery.mu.Lock()
				recovery.count = brc105RecoveryCapacity
				recovery.mu.Unlock()
			case "read-only":
				require.NoError(t, os.Chmod(recovery.dir, 0o500))
				t.Cleanup(func() { _ = os.Chmod(recovery.dir, 0o700) })
			case "file":
				require.NoError(t, os.RemoveAll(recovery.dir))
				require.NoError(t, os.WriteFile(recovery.dir, []byte("not a directory"), 0o600))
				t.Cleanup(func() { _ = os.Remove(recovery.dir); _ = os.MkdirAll(filepath.Clean(recovery.dir), 0o700) })
			}
			for _, id := range sdk411OptedRoutes {
				client := newSDK411Client(t, payingClient(t, brc105BuiltValid), f.client, "https://storage.invalid", f.nodeHex)
				reply := client.send(sdk411VectorOf(t, id, "header").Steps[0])
				if condition == "ready" {
					require.Equal(t, http.StatusPaymentRequired, reply.status, reply.body)
					continue
				}
				require.Equal(t, http.StatusServiceUnavailable, reply.status, "%s %s", id, reply.body)
				require.Contains(t, reply.body, "ERR_PAYMENT_RECORDING")
				require.NotEmpty(t, reply.header.Get("Retry-After"))
				require.Empty(t, reply.header.Get(headerBRC105Prefix))
			}
		})
	}
}

// Recognition reads only the route: after the price drops to zero, the
// multipart retry is still unwrapped and answered exactly as the header
// retry of the same SDK call (served free, its payment unused).
func TestMultipartRecognitionIgnoresThePrice(t *testing.T) {
	f, node := newSDK411Fixture(t)
	customer := payingClient(t, brc105BuiltValid)
	client := newSDK411Client(t, customer, f.client, "https://storage.invalid", f.nodeHex)
	header, multipart := sdk411VectorOf(t, "data-envelope", "header"), sdk411VectorOf(t, "data-envelope", "multipart")
	offer := client.send(header.Steps[0])
	require.Equal(t, http.StatusPaymentRequired, offer.status)
	payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
	f.srv.paymentGate.endpointPrices["/data"] = 0
	f.srv.paymentGate.priceSats = 0
	viaHeader := client.send(header.Steps[1].withPayment(t, *header.Payment, payment))
	viaMultipart := client.send(multipart.Steps[1].withPayment(t, *multipart.Payment, payment))
	require.Equal(t, http.StatusOK, viaHeader.status, viaHeader.body)
	require.Equal(t, viaHeader.status, viaMultipart.status)
	require.Equal(t, viaHeader.body, viaMultipart.body)
	require.Zero(t, node.inserted.Load())
}

// The keep-alive regression of slice M (B2) stays fixed on the new routes: two
// signed multipart payments in a row share one HTTP/1.1 connection.
func TestMultipartPaidRoutesReuseHTTP1Connection(t *testing.T) {
	f, node := newSDK411Fixture(t)
	server := httptest.NewServer(f.srv.Handler())
	t.Cleanup(server.Close)
	for _, id := range sdk411OptedRoutes {
		t.Run(id, func(t *testing.T) {
			v := sdk411VectorOf(t, id, "multipart")
			connections := make(chan httptrace.GotConnInfo, 4)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
					trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { connections <- info }}
					r = r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
				}
				return server.Client().Transport.RoundTrip(r)
			})
			customer := payingClient(t, brc105BuiltValid)
			client := newSDK411Client(t, customer, &http.Client{Transport: transport}, server.URL, f.nodeHex)
			before := node.inserted.Load()
			for range 2 {
				offer := client.send(v.Steps[0])
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, f.nodeHex)
				paid := client.send(v.Steps[1].withPayment(t, *v.Payment, payment))
				require.Equal(t, http.StatusOK, paid.status, paid.body)
				require.Equal(t, 1, paid.proto)
			}
			require.Equal(t, before+2, node.inserted.Load())
			require.Len(t, connections, 2)
			first, second := <-connections, <-connections
			require.True(t, second.Reused, "the second multipart payment opened a new connection")
			require.Equal(t, first.Conn, second.Conn)
		})
	}
}

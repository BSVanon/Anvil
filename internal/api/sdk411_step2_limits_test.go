package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// step2PlainVectors is one servable vector per step-2 row.
var step2PlainVectors = map[string]string{
	"POST /relay/q": "relay-plain", "POST /q/{id}": "queue-plain",
	"* /svc/{name}/... fixed price": "sidecar-fixed-plain", "* /svc/{name}/... pricing=sidecar": "sidecar-dynamic-plain",
}

// A payment JSON of exactly 4,194,304 bytes settles on each step-2 route. One
// byte more is refused with 431 ERR_MALFORMED_PAYMENT before any settlement:
// no wallet insertion, nothing served, and the prefix stays issued. An
// uncertain first insertion leaves the large record for its retry.
func TestMultipartPaymentAtLimitOnStep2Routes(t *testing.T) {
	for row, n := range newStep2Nodes(t) {
		t.Run(step2PlainVectors[row], func(t *testing.T) {
			v := sdk411VectorOf(t, step2PlainVectors[row], "multipart")
			customer := payingClient(t, brc105BuiltValid)
			customer.extra = []paidOut{{script: "006a" + strings.Repeat("00", 3<<20-4096)}}
			client := n.sdkClient(t, customer)
			quoteID := n.quote()
			offer := client.send(n.prepare(v.Steps[0], quoteID))
			require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
			require.Equal(t, "header, multipart", offer.header.Get(headerBRC105Transports))
			payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
			require.Greater(t, len(payment), brc105RecoveryMaxBytes)
			require.LessOrEqual(t, len(payment), maxBRC105MultipartPaymentBytes)
			inserted, effects := n.node.inserted.Load(), n.effects()

			over := payment + strings.Repeat(" ", maxBRC105MultipartPaymentBytes+1-len(payment))
			refused := client.send(n.prepare(v.Steps[1].withPayment(t, *v.Payment, over), quoteID))
			require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, refused.status, refused.body)
			require.Contains(t, refused.body, "ERR_MALFORMED_PAYMENT")
			require.Equal(t, inserted, n.node.inserted.Load())
			require.Equal(t, effects, n.effects())

			exact := payment + strings.Repeat(" ", maxBRC105MultipartPaymentBytes-len(payment))
			require.Len(t, exact, 4194304)
			retry := n.prepare(v.Steps[1].withPayment(t, *v.Payment, exact), quoteID)
			n.node.failNext.Store(true)
			pending := client.send(retry)
			require.Equal(t, http.StatusServiceUnavailable, pending.status, pending.body)
			require.Contains(t, pending.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
			settled := client.send(retry)
			require.Equal(t, http.StatusOK, settled.status, settled.body)
			require.Equal(t, inserted+1, n.node.inserted.Load())
			require.Equal(t, effects+1, n.effects())
		})
	}
}

// No offer is issued on a step-2 route while not even a header payment's
// record could be made: the recovery store full. The answer is a 503 with no
// prefix: ERR_PAYMENT_RECORDING with Retry-After on /relay/q and /q/{id}, the
// side-car's own ERR_SIDECAR_PAYMENT_UNAVAILABLE on a side-car. A store that
// can take a header payment's record but not the largest multipart payment's
// gets 4851987d's header-only offer instead (TestStep2DegradedOffersMatchBase).
// A disk with no room for a header payment's record (free space at or under
// brc105RecoveryMaxBytes, or a statfs error) answers as the full store does.
func TestStep2RoutesNeverQuoteWhenRecoveryCannotRecord(t *testing.T) {
	for _, condition := range []string{"full", "no-room", "statfs-error", "ready"} {
		t.Run(condition, func(t *testing.T) {
			for row, n := range newStep2Nodes(t) {
				recovery := n.srv.paymentGate.brc105.recovery
				switch condition {
				case "full":
					recovery.mu.Lock()
					recovery.count = brc105RecoveryCapacity
					recovery.mu.Unlock()
				case "no-room":
					setRecoveryDiskFree(recovery, func(string) (int64, error) { return brc105RecoveryMaxBytes, nil })
				case "statfs-error":
					setRecoveryDiskFree(recovery, func(string) (int64, error) { return 1 << 40, errors.New("statfs failed") })
				}
				client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
				reply := client.send(n.prepare(sdk411VectorOf(t, step2PlainVectors[row], "header").Steps[0], n.quote()))
				if condition == "ready" {
					require.Equal(t, http.StatusPaymentRequired, reply.status, "%s %s", row, reply.body)
					continue
				}
				require.Equal(t, http.StatusServiceUnavailable, reply.status, "%s %s", row, reply.body)
				require.Empty(t, reply.header.Get(headerBRC105Prefix), row)
				if strings.HasPrefix(row, "*") {
					// A side-car keeps its own documented refusal, as on BASE
					// when the recovery store is full.
					require.Contains(t, reply.body, "ERR_SIDECAR_PAYMENT_UNAVAILABLE", row)
					continue
				}
				require.Contains(t, reply.body, "ERR_PAYMENT_RECORDING", row)
				require.NotEmpty(t, reply.header.Get("Retry-After"), row)
			}
		})
	}
}

// One offer decides from one free-space reading: with readings of 16 MiB,
// then 0, then a statfs error, no reply contradicts the reading its offer
// last made. A reading with no room for a header payment's record gives no
// challenge (503 ERR_PAYMENT_RECORDING on /relay/q and /q/{id}); one with
// room for the largest record gives the multipart offer.
func TestStep2OfferDecidesFromOneDiskReading(t *testing.T) {
	type reading struct {
		free int64
		err  error
	}
	for row, n := range newStep2Nodes(t) {
		t.Run(step2PlainVectors[row], func(t *testing.T) {
			readings := []reading{{16 << 20, nil}, {0, nil}, {1 << 40, errors.New("statfs failed")}}
			var mu sync.Mutex
			var last reading
			reads := 0
			setRecoveryDiskFree(n.srv.paymentGate.brc105.recovery, func(string) (int64, error) {
				mu.Lock()
				defer mu.Unlock()
				last = readings[min(reads, len(readings)-1)]
				reads++
				return last.free, last.err
			})
			client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
			v := sdk411VectorOf(t, step2PlainVectors[row], "multipart")
			for offer := range len(readings) {
				reply := client.send(n.prepare(v.Steps[0], n.quote()))
				mu.Lock()
				used := last
				mu.Unlock()
				if used.err != nil || used.free <= brc105RecoveryMaxBytes {
					require.Empty(t, reply.header.Get(headerBRC105Prefix), "offer %d challenged after reading %+v: %s", offer, used, reply.body)
					require.Equal(t, http.StatusServiceUnavailable, reply.status, "offer %d: %s", offer, reply.body)
					if !strings.HasPrefix(row, "*") {
						require.Contains(t, reply.body, "ERR_PAYMENT_RECORDING", "offer %d", offer)
					}
					continue
				}
				require.Greater(t, used.free, int64(brc105StorageRecoveryMaxBytes))
				require.Equal(t, http.StatusPaymentRequired, reply.status, "offer %d: %s", offer, reply.body)
				require.NotEmpty(t, reply.header.Get(headerBRC105Prefix), "offer %d", offer)
				require.Equal(t, "header, multipart", reply.header.Get(headerBRC105Transports), "offer %d", offer)
			}
		})
	}
}

// The keep-alive regression of slice M (B2) stays fixed on the step-2 routes:
// two signed multipart payments in a row share one HTTP/1.1 connection.
func TestStep2MultipartRoutesReuseHTTP1Connection(t *testing.T) {
	for row, n := range newStep2Nodes(t) {
		t.Run(step2PlainVectors[row], func(t *testing.T) {
			server := httptest.NewServer(n.handler)
			t.Cleanup(server.Close)
			v := sdk411VectorOf(t, step2PlainVectors[row], "multipart")
			connections := make(chan httptrace.GotConnInfo, 4)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
					trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { connections <- info }}
					r = r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
				}
				return server.Client().Transport.RoundTrip(r)
			})
			customer := payingClient(t, brc105BuiltValid)
			client := newSDK411Client(t, customer, &http.Client{Transport: transport}, server.URL, n.nodeHex)
			before := n.node.inserted.Load()
			for range 2 {
				quoteID := n.quote()
				offer := client.send(n.prepare(v.Steps[0], quoteID))
				require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
				payment, _ := sdk411Payment(t, customer, offer.header, n.nodeHex)
				paid := client.send(n.prepare(v.Steps[1].withPayment(t, *v.Payment, payment), quoteID))
				require.Equal(t, http.StatusOK, paid.status, paid.body)
				require.Equal(t, 1, paid.proto)
			}
			require.Equal(t, before+2, n.node.inserted.Load())
			require.Len(t, connections, 2)
			first, second := <-connections, <-connections
			require.True(t, second.Reused, "the second multipart payment opened a new connection")
			require.Equal(t, first.Conn, second.Conn)
		})
	}
}

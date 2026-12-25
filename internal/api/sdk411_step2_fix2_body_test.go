package api

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/stretchr/testify/require"
)

// readCountingTransport declares each body's length, as declaredTransport does,
// and counts the body bytes the node reads.
type readCountingTransport struct {
	base http.RoundTripper
	read *atomic.Int64
}

type readCountingBody struct {
	io.Reader
	read *atomic.Int64
}

func (c readCountingBody) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c readCountingBody) Close() error { return nil }

func (c readCountingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.ContentLength = int64(len(body))
		r.Body = readCountingBody{bytes.NewReader(body), c.read}
	}
	return c.base.RoundTrip(r)
}

// sendSidecarForm sends a signed form to /svc/x/a and returns the status on
// the wire (a refusal before BRC-31 signs a response errors the client) and
// the body bytes the node read.
func sendSidecarForm(t *testing.T, f *paidSidecarFixture, contentType string, body []byte) (int, int64) {
	t.Helper()
	var read atomic.Int64
	status := 0
	transport := readCountingTransport{base: f.client.Transport, read: &read}
	recording := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/.well-known/auth" {
			return transport.RoundTrip(r)
		}
		read.Store(0)
		resp, err := transport.RoundTrip(r)
		if err == nil {
			status = resp.StatusCode
		}
		return resp, err
	})
	resp, err := multipartTestClient(payingClient(t, brc105BuiltValid), recording, contentType).Fetch(t.Context(),
		"https://storage.invalid/svc/x/a",
		&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType}, Body: body})
	if err == nil {
		_ = resp.Body.Close()
	}
	return status, read.Load()
}

const fix2FakePayment = `{"transaction":"AA==","derivationPrefix":"aQ==","derivationSuffix":"YQ=="}`

// Fix 2, item 4 (N5): a declared payment form longer than the 7 MiB form cap
// but within an 8 MiB entry limit is refused with 413 once its payment
// prefix matches, before it reserves anything for its declared length. The
// guard here holds exactly one full 7 MiB form's reservation, so a
// reservation for the declared 7.5 MiB would answer 503.
func TestSidecarPaymentFormOverTheFormCapReservesNothing(t *testing.T) {
	const boundary = "app-form"
	const contentType = "multipart/form-data; boundary=" + boundary
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.MaxBodyBytes = 410, 8<<20 }, nil)
	form := routeguard.Route{MaxBody: maxBRC105MultipartBodyBytes, Expansion: brc31BodyExpansion, BEEFParse: true}
	pool, _ := form.Reservation(maxBRC105MultipartBodyBytes)
	guard := routeguard.New(pool, 1, routeguard.JSONSlots, 50*time.Millisecond)
	f.srv.brc31BodyGuard = guard
	body := []byte(multipartPaymentWire(boundary, fix2FakePayment, "text/plain", strings.Repeat("x", 7<<20+512<<10)))
	require.Greater(t, len(body), maxBRC105MultipartBodyBytes)
	require.Less(t, len(body), 8<<20)
	status, _ := sendSidecarForm(t, f, contentType, body)
	require.Equal(t, http.StatusRequestEntityTooLarge, status)
	require.Zero(t, guard.Reserved())
	require.Empty(t, f.stub.recorded(), "nothing reaches the side-car")
	require.Empty(t, f.wallet.internalized(), "nothing is settled")
}

// Fix 2, item 5 (R1): an entry that takes no BRC-105 payment (free) refuses
// any form over its max_body_bytes with 413 unread, a payment form included,
// as on 4851987d. A priced entry reads a payment form past its own limit
// under the form cap (the payment answers it, never a 413), and refuses a
// native form over its limit with the same 413.
func TestFreeSidecarFormOverTheEntryLimitIsRefusedUnread(t *testing.T) {
	const boundary = "app-form"
	const contentType = "multipart/form-data; boundary=" + boundary
	padding := strings.Repeat("x", 2<<20)
	native := []byte("--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n" + padding + "\r\n--" + boundary + "--\r\n")
	// A payment form over the entry's limit whose body part is within it.
	largePayment := strings.TrimSuffix(fix2FakePayment, "}") + `,"pad":"` + padding + `"}`
	payment := []byte(multipartPaymentWire(boundary, largePayment, "text/plain", "x"))

	free := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.MaxBodyBytes = 0, 1<<20 }, nil)
	for name, body := range map[string][]byte{"native": native, "payment": payment} {
		status, read := sendSidecarForm(t, free, contentType, body)
		require.Equal(t, http.StatusRequestEntityTooLarge, status, name)
		// At most the one-byte probe serveAndAbandonUnread makes after the
		// answer (handler_wrap.go), as on 4851987d: nothing before it.
		require.LessOrEqual(t, read, int64(1), "%s: refused unread", name)
	}
	require.Empty(t, free.stub.recorded())

	priced := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.MaxBodyBytes = 410, 1<<20 }, nil)
	status, read := sendSidecarForm(t, priced, contentType, payment)
	require.Equal(t, http.StatusPaymentRequired, status, "the payment answers it: a prefix this node never issued")
	require.EqualValues(t, len(payment), read, "the payment form is read under the form cap")
	status, _ = sendSidecarForm(t, priced, contentType, native)
	require.Equal(t, http.StatusRequestEntityTooLarge, status)
	require.Empty(t, priced.stub.recorded())
	require.Empty(t, priced.wallet.internalized())
}

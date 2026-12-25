package api

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/stretchr/testify/require"
)

// declaredTransport sends every request with its body's length declared.
// (Go AuthFetch hands its transport a body with ContentLength 0, which the
// node reads as undeclared, so a declared test needs this.)
type declaredTransport struct{ base http.RoundTripper }

func (d declaredTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.ContentLength = int64(len(body))
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return d.base.RoundTrip(r)
}

// chunkedTransport sends every request with no declared length.
type chunkedTransport struct{ base http.RoundTripper }

func (c chunkedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil && r.Body != http.NoBody {
		r.ContentLength = -1
		r.Body = io.NopCloser(io.MultiReader(r.Body))
	}
	return c.base.RoundTrip(r)
}

// Fix 1, N1 (the side-car HARD RULE): an app's own signed form keeps the
// entry's max_body_bytes, declared or chunked, as on 4851987d: a 7.5 MiB form
// whose first part is not the payment reaches a free entry allowing 8 MiB byte
// for byte. The 7 MiB form cap applies only to a payment form: one over it is
// refused with 413 at the read, before any settlement or forward.
func TestSidecarNativeFormKeepsTheEntryLimit(t *testing.T) {
	const boundary = "app-form"
	const contentType = "multipart/form-data; boundary=" + boundary
	padding := strings.Repeat("x", 7<<20+512<<10)
	native := []byte("--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n" + padding + "\r\n--" + boundary + "--\r\n")
	free := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.MaxBodyBytes = 0, 8<<20 }, nil)
	caller := payingClient(t, brc105BuiltValid)
	for framing, transport := range map[string]http.RoundTripper{
		"declared": declaredTransport{free.client.Transport}, "chunked": chunkedTransport{free.client.Transport},
	} {
		before := len(free.stub.recorded())
		status := 0
		recording := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := transport.RoundTrip(r)
			if err == nil && r.URL.Path != "/.well-known/auth" {
				status = resp.StatusCode
			}
			return resp, err
		})
		resp, err := multipartTestClient(caller, recording, contentType).Fetch(t.Context(), "https://storage.invalid/svc/x/a",
			&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType}, Body: native})
		require.Equal(t, http.StatusOK, status, framing)
		require.NoError(t, err, framing)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, framing)
		calls := free.stub.recorded()
		require.Len(t, calls, before+1, framing)
		require.Equal(t, native, calls[before].body, framing)
		require.Equal(t, contentType, calls[before].header.Get("Content-Type"), framing)
	}

	priced := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.MaxBodyBytes = 410, 8<<20 }, nil)
	form := []byte(multipartPaymentWire(boundary, `{"transaction":"AA==","derivationPrefix":"aQ==","derivationSuffix":"YQ=="}`, "text/plain", padding))
	for framing, transport := range map[string]http.RoundTripper{
		"declared": declaredTransport{priced.client.Transport}, "chunked": chunkedTransport{priced.client.Transport},
	} {
		// The refusal comes before BRC-31 signs a response, so the client
		// reports an error; the status is read off the wire.
		status := 0
		recording := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := transport.RoundTrip(r)
			if err == nil && r.URL.Path != "/.well-known/auth" {
				status = resp.StatusCode
			}
			return resp, err
		})
		resp, err := multipartTestClient(caller, recording, contentType).Fetch(t.Context(), "https://storage.invalid/svc/x/a",
			&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType}, Body: form})
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Equal(t, http.StatusRequestEntityTooLarge, status, framing)
	}
	require.Empty(t, priced.stub.recorded(), "nothing reaches the side-car")
	require.Empty(t, priced.wallet.internalized(), "nothing is settled")
}

// Fix 1, N4: a paid queue send with no quote ID, or one no quote could have,
// is refused before any 402 with the queue's own 404 ERR_TOLL_QUOTE_INVALID,
// on the quote step of either transport's recorded call: no prefix is issued
// and nothing is charged. An unknown well-formed quote is still decided after
// settlement, as before.
func TestQueueQuoteFormatRefusedBeforeTheOffer(t *testing.T) {
	n := newStep2QueueNode(t)
	for _, transport := range []string{"header", "multipart"} {
		quote := sdk411VectorOf(t, "queue-plain", transport).Steps[0]
		for name, quoteID := range map[string]string{"missing": "", "malformed": "not-a-quote", "short": "00ff"} {
			client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
			reply := client.send(n.prepare(quote, quoteID))
			require.Equal(t, http.StatusNotFound, reply.status, "%s %s %s", transport, name, reply.body)
			require.Contains(t, reply.body, "ERR_TOLL_QUOTE_INVALID", name)
			require.Empty(t, reply.header.Get(headerBRC105Prefix), name)
			require.Zero(t, n.node.inserted.Load(), name)
		}
	}
	// A well-formed ID no quote was issued for (toll 0, then filler) still
	// gets the offer: only its bytes are checked before the 402.
	client := n.sdkClient(t, payingClient(t, brc105BuiltValid))
	unknown := strings.Repeat("00", 8) + strings.Repeat("ab", capbox.IDBytes-8)
	offer := client.send(n.prepare(sdk411VectorOf(t, "queue-plain", "header").Steps[0], unknown))
	require.Equal(t, http.StatusPaymentRequired, offer.status, offer.body)
}

// Fix 1, N6: the auth=none refusal recognizes a payment form as the BRC-31
// chain does, a noncanonical first part named x-bsv-payment included: it is
// refused and its payment part never reaches the side-car.
func TestPublicSidecarRefusesANoncanonicalPaymentForm(t *testing.T) {
	n, sf := newStep2SidecarNode(t, false)
	entry, ok := n.srv.sidecars.Get("x")
	require.True(t, ok)
	entry.Auth, entry.PriceSats = "none", 0
	require.NoError(t, n.srv.sidecars.Set(entry))
	require.Eventually(t, func() bool { return n.srv.sidecars.Healthy("x") }, 3e9, 5e6)
	step := sdk411VectorOf(t, "sidecar-fixed-plain", "multipart").Steps[1]
	body := []byte("--b\r\nContent-Type: application/json\r\nContent-Disposition: form-data; name=\"x-bsv-payment\"\r\n\r\n{}\r\n" +
		"--b\r\nContent-Disposition: form-data; name=\"body\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--b--\r\n")
	encoded := base64.StdEncoding.EncodeToString(body)
	step.Body = &encoded
	step.Headers = map[string]string{"content-type": "multipart/form-data; boundary=b"}
	reply := n.sdkClient(t, payingClient(t, brc105BuiltValid)).send(step)
	require.Equal(t, http.StatusBadRequest, reply.status, reply.body)
	require.Contains(t, reply.body, "ERR_MALFORMED_PAYMENT")
	require.Empty(t, sf.stub.recorded(), "no payment bytes reach the side-car")
}

// Fix 1, N3: a fixed side-car that also takes direct payments answers its
// direct offer alone (a 402 with no BRC-105 headers) while the recovery store
// is full, and adds a header-only BRC-105 offer while the store can take a
// header payment's record but not the largest multipart payment's. Fix 2,
// item 3: a read-only directory or a file in its place records no payment,
// so it answers as the full store does.
func TestFixedSidecarWithDirectPaymentWhenRecordingIsLimited(t *testing.T) {
	for _, state := range []string{"full", "low-disk", "read-only", "file"} {
		f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
		f.srv.paymentGate.arcClient = usePaymentTransport(t, nil)
		recovery := f.srv.paymentGate.brc105.recovery
		switch state {
		case "full":
			recovery.mu.Lock()
			recovery.count = brc105RecoveryCapacity
			recovery.mu.Unlock()
		case "low-disk":
			setRecoveryDiskFree(recovery, func(string) (int64, error) { return 1 << 20, nil })
		case "read-only":
			require.NoError(t, os.Chmod(recovery.dir, 0o500))
			t.Cleanup(func() { _ = os.Chmod(recovery.dir, 0o700) })
		case "file":
			replaceRecoveryDirWithFile(t, recovery.dir)
		}
		_, _, w := newKeyWallet(t)
		_, _, capture, err := f.fetch(t, unpayingClient{w}, http.MethodPost, "/svc/x/a", map[string]string{"Content-Type": "text/plain"}, []byte("x"))
		require.Error(t, err, state)
		require.NotNil(t, capture.offer, state)
		require.Equal(t, http.StatusPaymentRequired, capture.offer.StatusCode, state)
		require.Empty(t, capture.offer.Header.Get(headerBRC105Transports), state)
		if state != "low-disk" {
			require.Empty(t, capture.offer.Header.Get(headerBRC105Prefix), state)
		} else {
			require.NotEmpty(t, capture.offer.Header.Get(headerBRC105Prefix), state)
		}
		require.Empty(t, f.stub.recorded(), state)
	}
}

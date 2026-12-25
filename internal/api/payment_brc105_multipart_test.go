package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"
)

func multipartPaymentWire(boundary, payment, contentType, body string) string {
	wire := "--" + boundary + "\r\n" +
		"Content-Disposition: form-data; name=\"x-bsv-payment\"\r\n" +
		"Content-Type: application/json\r\n\r\n" + payment
	if contentType != "" {
		wire += "\r\n--" + boundary + "\r\n" +
			"Content-Disposition: form-data; name=\"body\"\r\n" +
			"Content-Type: " + contentType + "\r\n\r\n" + body
	}
	return wire + "\r\n--" + boundary + "--\r\n"
}

func multipartTestClient(caller wallet.Interface, base http.RoundTripper, contentType string) *authhttp.AuthFetch {
	// The Go AuthFetch signs the legacy preimage and reconstructs the wire
	// request from it. Restore the full wire header for legacy interoperability.
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Content-Type") == "multipart/form-data" {
			r.Header.Set("Content-Type", contentType)
		}
		return base.RoundTrip(r)
	})
	return authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
}

func stagedMultipartPayment(t *testing.T, caller wallet.Interface, base http.RoundTripper, path, body string) (string, http.Header) {
	t.Helper()
	blocked := errors.New("payment held before submission")
	var payment string
	capture := &brc105CaptureTransport{base: base}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if payment = r.Header.Get(HeaderBSVPayment); payment != "" {
			return nil, blocked
		}
		return capture.RoundTrip(r)
	})
	client := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: transport}), authhttp.WithoutLogging())
	_, err := client.Fetch(t.Context(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Body: []byte(body), Headers: map[string]string{"Content-Type": "application/json"},
	})
	require.ErrorIs(t, err, blocked)
	require.NotEmpty(t, payment)
	return payment, capture.challenge()
}

func sendStorageMultipart(t *testing.T, f *storageUploadFixture, caller wallet.Interface, path, payment, body string) (storageResultReply, error) {
	t.Helper()
	return sendStorageMultipartType(t, f, caller, path, payment, body, "application/json")
}

func sendStorageMultipartType(t *testing.T, f *storageUploadFixture, caller wallet.Interface, path, payment, body, innerType string) (storageResultReply, error) {
	t.Helper()
	boundary := rand.Text()
	contentType := "multipart/form-data; boundary=" + boundary
	client := multipartTestClient(caller, f.client.Transport, contentType)
	response, err := client.Fetch(t.Context(), "https://storage.invalid"+path, &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType},
		Body: []byte(multipartPaymentWire(boundary, payment, innerType, body)),
	})
	if err != nil {
		return storageResultReply{}, err
	}
	return readStorageResult(response)
}

func TestBRC105MultipartStorageReplayRecoveryAndRenewal(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	var charges atomic.Int32
	f.srv.beforeStorageCharge = func() { charges.Add(1) }
	node := &brc105ScriptedWallet{Interface: f.wallet, settle: func(call int, args wallet.InternalizeActionArgs) (*wallet.InternalizeActionResult, error) {
		if call == 1 {
			return nil, context.DeadlineExceeded
		}
		return f.wallet.InternalizeAction(context.Background(), args, "")
	}}
	f.srv.paymentGate.brc105.wallet = node

	data := []byte("pinned multipart upload")
	hash := sha256.Sum256(data)
	upload := fmt.Sprintf(`{"fileSize":%d,"retentionPeriod":60,"sha256":"%x"}`, len(data), hash)
	payment, offer := stagedMultipartPayment(t, customer, f.client.Transport, "/upload", upload)
	require.Equal(t, "header, multipart", offer.Get(headerBRC105Transports))
	require.Contains(t, offer.Get("Access-Control-Expose-Headers"), headerBRC105Transports)
	require.Equal(t, corsPaidExposedHeaders+", "+headerBRC105Transports, offer.Get("Access-Control-Expose-Headers"))
	// Keep the same payment but exceed the auth layer's original body cap.
	largePayment := strings.TrimSuffix(payment, "}") + `,"padding":"` + strings.Repeat("x", int(maxBRC31DefaultBody)) + `"}`
	first, err := sendStorageMultipart(t, f, customer, "/upload", largePayment, upload)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, first.status)
	require.Contains(t, first.body, "ERR_PAYMENT_OUTCOME_UNCERTAIN")
	require.Zero(t, charges.Load())

	recovered, err := sendStorageMultipart(t, f, customer, "/upload", largePayment, upload)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, recovered.status)
	again, err := sendStorageMultipart(t, f, customer, "/upload", largePayment, upload)
	assertStorageReplay(t, again, recovered, err)
	headerClient := authhttp.New(customer, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	header, err := fetchStorageResult(t, headerClient, "/upload", upload, payment)
	assertStorageReplay(t, header, recovered, err)
	require.EqualValues(t, 1, charges.Load())
	require.Equal(t, 2, node.callCount())
	require.Len(t, f.wallet.internalized(), 1)
	require.EqualValues(t, len(data), f.store.Status().Reserved)

	link, id := resultUploadLink(t, recovered)
	wrong := storageDirectPut(t, f, link, []byte(strings.Repeat("x", len(data))))
	require.Equal(t, http.StatusBadRequest, wrong.Code)
	require.Equal(t, "ERR_HASH_MISMATCH", codeOf(t, wrong))
	require.Equal(t, http.StatusOK, storageDirectPut(t, f, link, data).Code)
	before, ok, err := f.store.Get(id)
	require.NoError(t, err)
	require.True(t, ok)

	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":60}`, storageTestURL(t, data))
	renewPayment, renewOffer := stagedMultipartPayment(t, customer, f.client.Transport, "/renew", renew)
	require.Equal(t, "header, multipart", renewOffer.Get(headerBRC105Transports))
	renewed, err := sendStorageMultipart(t, f, customer, "/renew", renewPayment, renew)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, renewed.status)
	after, ok, err := f.store.Get(id)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 3600, after.Expiry-before.Expiry)
	require.EqualValues(t, 2, charges.Load())
	require.Len(t, f.wallet.internalized(), 2)
}

// An app's own form reaches a side-car untouched: a signed multipart body
// whose first part is not the reserved payment part is forwarded byte for
// byte on the quote and on the paid dispatch. A form whose first part is the
// reserved payment part is a BRC-118 payment since side-cars accept
// multipart: it is answered exactly as the same payment on the header
// transport, and nothing is forwarded.
func TestBRC105MultipartNativeSidecarForm(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	caller := payingClient(t, brc105BuiltValid)
	const boundary = "app-form"
	const contentType = "multipart/form-data; boundary=" + boundary
	body := []byte("--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"\r\nContent-Type: text/plain\r\n\r\nopaque\x00bytes\r\n--" + boundary + "--\r\n")
	client := multipartTestClient(caller, f.client.Transport, contentType)
	resp, err := client.Fetch(t.Context(), "https://storage.invalid/svc/x/a", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType}, Body: body,
	})
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	calls := f.stub.recorded()
	require.Len(t, calls, 2, "quote and paid dispatch")
	for _, call := range calls {
		require.Equal(t, body, call.body)
		require.Equal(t, contentType, call.header.Get("Content-Type"))
	}
	require.Equal(t, []uint64{50}, f.wallet.internalized())

	const payment = `{"transaction":"AA==","derivationPrefix":"aQ==","derivationSuffix":"YQ=="}`
	answers := map[string]*brc105ReplyCapture{}
	for name, send := range map[string]func(http.RoundTripper) error{
		"multipart": func(rt http.RoundTripper) error {
			form := []byte(multipartPaymentWire(boundary, payment, "text/plain", "opaque\x00bytes"))
			_, err := multipartTestClient(caller, rt, contentType).Fetch(t.Context(), "https://storage.invalid/svc/x/a",
				&authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost, Headers: map[string]string{"Content-Type": contentType}, Body: form})
			return err
		},
		"header": func(rt http.RoundTripper) error {
			_, err := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: rt}), authhttp.WithoutLogging()).Fetch(t.Context(),
				"https://storage.invalid/svc/x/a", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodPost,
					Headers: map[string]string{"Content-Type": "text/plain", HeaderBSVPayment: payment}, Body: []byte("opaque\x00bytes")})
			return err
		},
	} {
		capture := &brc105ReplyCapture{base: f.client.Transport}
		require.Error(t, send(capture), name, "the 402 carries no offer to pay")
		answers[name] = capture
	}
	require.Equal(t, http.StatusPaymentRequired, answers["header"].status)
	require.Contains(t, answers["header"].body, codePaymentRequired)
	require.Equal(t, answers["header"].status, answers["multipart"].status)
	require.Equal(t, answers["header"].body, answers["multipart"].body)
	require.Len(t, f.stub.recorded(), 2, "no payment bytes reach the side-car")
	require.Equal(t, []uint64{50}, f.wallet.internalized())
}

// brc105ReplyCapture records the last non-handshake answer's status and body.
type brc105ReplyCapture struct {
	base   http.RoundTripper
	status int
	body   string
}

func (c *brc105ReplyCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if err != nil || r.URL.Path == "/.well-known/auth" {
		return resp, err
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	c.status, c.body = resp.StatusCode, string(raw)
	return resp, nil
}

// A side-car offer names the multipart transport on every method that can
// carry a form; GET and HEAD offers stay header-only (SDK 4.1.1 never sends
// a form on them).
func TestBRC105MultipartOffersExcludeGetAndHead(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) {
		e.PriceSats = 10
		e.Methods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	}, nil)
	_, _, w := newKeyWallet(t)
	client := unpayingClient{w}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		_, _, capture, err := f.fetch(t, client, method, "/svc/x/a", nil, nil)
		require.Error(t, err, method)
		require.NotNil(t, capture.offer, method)
		headers := capture.offer.Header
		require.NotEmpty(t, headers.Get(headerBRC105Prefix), method)
		if method == http.MethodGet {
			require.Empty(t, headers.Get(headerBRC105Transports), method)
			require.Equal(t, corsPaidExposedHeaders, headers.Get("Access-Control-Expose-Headers"), method)
			continue
		}
		require.Equal(t, "header, multipart", headers.Get(headerBRC105Transports), method)
		require.Equal(t, corsPaidExposedHeaders+", "+headerBRC105Transports, headers.Get("Access-Control-Expose-Headers"), method)
	}
	// A HEAD dispatched by a GET mux pattern must keep the GET offer shape.
	paid := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(c *ServerConfig) {
		c.EndpointPrices["/status"] = 10
	})
	capture := &brc105CaptureTransport{base: paid.client.Transport}
	head := authhttp.New(client, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	_, _ = head.Fetch(t.Context(), "https://storage.invalid/status", &authhttp.SimplifiedFetchRequestOptions{Method: http.MethodHead})
	require.NotEmpty(t, capture.challenge().Get(headerBRC105Prefix))
	require.Empty(t, capture.challenge().Get(headerBRC105Transports))
	require.Equal(t, corsPaidExposedHeaders, capture.challenge().Get("Access-Control-Expose-Headers"))
}

func TestBRC105MultipartUnwrapWithoutBody(t *testing.T) {
	const payment = `{"transaction":"AA==","derivationPrefix":"aQ==","derivationSuffix":"YQ=="}`
	const boundary = "payment-only"
	wire := multipartPaymentWire(boundary, payment, "", "")
	req := httptest.NewRequest(http.MethodPost, "/example", strings.NewReader(wire))
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	form := brc105MultipartRequest{boundary: boundary, wire: []byte(wire), maxBody: 0}
	req = req.WithContext(context.WithValue(req.Context(), brc105MultipartKey{}, form))
	w := httptest.NewRecorder()
	new(Server).unwrapBRC105Multipart(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, payment, r.Header.Get(HeaderBSVPayment))
		require.Empty(t, r.Header.Get("Content-Type"))
		require.Zero(t, r.ContentLength)
		require.Equal(t, http.NoBody, r.Body)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestBRC105MultipartMalformedAndBounds(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	caller := payingClient(t, brc105BuiltValid)
	const boundary = "strict-boundary"
	const outerType = "multipart/form-data; boundary=\"" + boundary + "\""
	const innerType = "application/json; charset=utf-8"
	const payment = `{"derivationPrefix":"aQ==","derivationSuffix":"YQ==","transaction":"AA=="}`
	good := multipartPaymentWire(boundary, payment, innerType, "{}")
	client := multipartTestClient(caller, f.client.Transport, outerType)
	for _, tc := range []struct {
		name, body, header string
		status             int
		code               string
	}{
		{"preamble", "unexpected\r\n" + good, "", 400, "ERR_MALFORMED_PAYMENT"},
		{"trailer", good + "unexpected", "", 400, "ERR_MALFORMED_PAYMENT"},
		{"payment type", strings.Replace(good, "application/json", "text/plain", 1), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"wrong body name", strings.Replace(good, `name="body"`, `name="extra"`, 1), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"duplicate payment", strings.Replace(good, `name="body"`, `name="x-bsv-payment"`, 1), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"extra part", strings.TrimSuffix(good, "--\r\n") + "\r\nContent-Disposition: form-data; name=\"extra\"\r\n\r\nmore\r\n--" + boundary + "--\r\n", "", 400, "ERR_MALFORMED_PAYMENT"},
		{"bad inner type", multipartPaymentWire(boundary, payment, "application/json\t; x=x", "{}"), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"no final CRLF", strings.TrimSuffix(good, "\r\n"), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"both transports", good, payment, 400, "ERR_MALFORMED_PAYMENT"},
		{"bad payment JSON", multipartPaymentWire(boundary, "[broken", "", ""), "", 400, "ERR_MALFORMED_PAYMENT"},
		{"payment too large", multipartPaymentWire(boundary, strings.Repeat("x", maxBRC105MultipartPaymentBytes+1), "", ""), "", 431, "ERR_MALFORMED_PAYMENT"},
		{"inner too large", multipartPaymentWire(boundary, payment, innerType, strings.Repeat("x", int(maxBRC31DefaultBody)+1)), "", 413, "request body too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Content-Type": outerType}
			if tc.header != "" {
				headers[HeaderBSVPayment] = tc.header
			}
			resp, err := client.Fetch(t.Context(), "https://storage.invalid/upload", &authhttp.SimplifiedFetchRequestOptions{
				Method: http.MethodPost, Headers: headers, Body: []byte(tc.body),
			})
			require.NoError(t, err)
			reply, err := readStorageResult(resp)
			require.NoError(t, err)
			require.Equal(t, tc.status, reply.status, reply.body)
			require.Contains(t, reply.body, tc.code)
		})
	}
	// An oversized native request still fails at the auth layer, so the
	// client sees the unsigned refusal that the old body bound produced.
	_, err := client.Fetch(t.Context(), "https://storage.invalid/upload", &authhttp.SimplifiedFetchRequestOptions{
		Method: http.MethodPost, Headers: map[string]string{"Content-Type": outerType},
		Body: []byte("--" + boundary + "\r\nContent-Disposition: form-data; name=\"native\"\r\n\r\n" +
			strings.Repeat("x", int(maxBRC31DefaultBody)+1) + "\r\n--" + boundary + "--\r\n"),
	})
	require.ErrorContains(t, err, "status 413")
	require.ErrorContains(t, err, "request body too large")

	header := authhttp.New(caller, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging())
	oversizedHeader := payment + strings.Repeat(" ", maxPaymentHeaderBytes+1-len(payment))
	rejected, err := fetchStorageResult(t, header, "/upload", `{"fileSize":4,"retentionPeriod":60}`, oversizedHeader)
	require.NoError(t, err)
	require.Equal(t, http.StatusRequestHeaderFieldsTooLarge, rejected.status, rejected.body)
	require.Contains(t, rejected.body, "ERR_MALFORMED_PAYMENT")
	require.Empty(t, f.wallet.internalized())
}

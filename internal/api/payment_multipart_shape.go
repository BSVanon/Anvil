package api

import (
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

// sdkFormKeepsShape reports whether SDK 4.1.1's multipart retry of a quoted
// request with this Content-Type and body hands the handler the request the
// header retry does (the recorded corpus, testdata/sdk411_corpus, shows
// each case). Two quoted shapes do not survive the form:
//   - an empty body under a type: a call with no body is sent as the
//     payment part alone, its type dropped (paymentTransport.js
//     preparePaymentTransport), so the retry cannot name the quoted type;
//   - `{}` under a JSON type: AuthFetch sends `{}` for a JSON call with no
//     body (defaultRequestBody), and the form of that call carries no body.
//
// An empty body with no type survives: both a bodyless call (payment part
// alone) and an untyped zero-byte body (an empty octet-stream part,
// innerTypeNeutral) read back as no type and no body.
func sdkFormKeepsShape(contentType string, empty, braces bool) bool {
	if empty {
		return contentType == ""
	}
	return !braces || !strings.Contains(strings.ToLower(contentType), "application/json")
}

var (
	emptyBodyHash  = sha256.Sum256(nil)
	bracesBodyHash = sha256.Sum256([]byte("{}"))
)

// bodyKeepsShape is sdkFormKeepsShape for a quoted request whose body BRC-31
// has bounded and buffered: r.ContentLength is its length. Only a two-byte
// body is read.
func bodyKeepsShape(r *http.Request) bool {
	braces := false
	if r.ContentLength == 2 {
		braces = string(boundedRequestBody(r)) == "{}"
	}
	return sdkFormKeepsShape(r.Header.Get("Content-Type"), r.ContentLength == 0, braces)
}

// sidecarKeepsShape is sdkFormKeepsShape for a side-car request, from the
// body digest the scope was bound over (the side-car body is buffered by its
// reservation, not left on r).
func sidecarKeepsShape(r *http.Request) bool {
	scope := sidecarRequestOf(r)
	return sdkFormKeepsShape(r.Header.Get("Content-Type"), scope.bodyHash == emptyBodyHash, scope.bodyHash == bracesBodyHash)
}

// offerAdvertisesMultipart is whether an offer on row for r names the
// multipart transport.
func (row paymentBindingRow) offerAdvertisesMultipart(r *http.Request) bool {
	return row.Multipart && (row.keepsShape == nil || row.keepsShape(r))
}

// maxUnverifiedFormHead bounds the bytes an auth=none side-car request's
// body is held back by to recognize a payment form's first part (its
// delimiter and MIME headers).
const maxUnverifiedFormHead = 8 << 10

var errUnverifiedPaymentForm = errors.New("a BRC-118 payment form on a route with no BRC-31 chain")

// holdUnverifiedPaymentForm guards a signed multipart request to a side-car
// route with no BRC-31 chain: an entry switched to auth=none after its offer.
// A payment form's signature cannot be verified there, so it is never
// unwrapped (BRC-118 §6.1), and its bytes are never forwarded. Recognition is
// the BRC-31 chain's (startsWithPayment: the boundary grammar and a first part
// named x-bsv-payment, canonical or not), over the body's first bytes, read
// only when the forward reads the body: under the entry's own deadline and
// limits, after every check the forward makes first. Any other body reaches
// the side-car byte for byte, and a read error reaches the forward as it came.
func holdUnverifiedPaymentForm(r *http.Request, entry sidecar.Entry) *http.Request {
	if r.Header.Get("X-BSV-Auth-Version") == "" || r.Body == nil || r.Body == http.NoBody {
		return r
	}
	types := r.Header.Values("Content-Type")
	if len(types) != 1 {
		return r
	}
	match := brc105BoundaryPattern.FindStringSubmatch(types[0])
	if match == nil {
		return r
	}
	limit := int64(maxUnverifiedFormHead)
	if entry.Stream != sidecar.StreamResponse || entry.PriceSats != 0 || entry.Pricing == sidecar.PricingSidecar {
		// The forward reads at most max_body_bytes + 1 of a body it does not
		// stream; holding back more could turn its 413 into a wait.
		limit = min(limit, entry.MaxBodyBytes+1)
	}
	r.Body = &unverifiedFormBody{body: r.Body, boundary: match[1] + match[2], limit: int(limit)}
	return r
}

// unverifiedFormBody reads ahead up to limit bytes on its first Read and
// hands them on only when they do not start a payment form.
type unverifiedFormBody struct {
	body     io.ReadCloser
	boundary string
	limit    int
	started  bool
	head     []byte
	err      error // how the read-ahead ended: nil, io.EOF or the read error
	refused  atomic.Bool
}

func (b *unverifiedFormBody) Read(p []byte) (int, error) {
	if !b.started {
		b.started = true
		b.readHead()
	}
	if len(b.head) > 0 {
		n := copy(p, b.head)
		b.head = b.head[n:]
		return n, nil
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.body.Read(p)
}

func (b *unverifiedFormBody) readHead() {
	head := make([]byte, b.limit)
	n := 0
	for n < b.limit && b.err == nil {
		var k int
		k, b.err = b.body.Read(head[n:])
		n += k
	}
	if (brc105MultipartRequest{boundary: b.boundary, wire: head[:n]}).startsWithPayment() {
		if b.err == nil || b.err == io.EOF {
			b.refused.Store(true)
			b.err = errUnverifiedPaymentForm
		}
		return // a payment form's bytes are never handed on
	}
	b.head = head[:n]
}

func (b *unverifiedFormBody) Close() error { return b.body.Close() }

// unverifiedPaymentFormRefused reports that r's body was held back as a
// payment form: the side-car failure that read produced is answered as a
// malformed payment instead.
func unverifiedPaymentFormRefused(r *http.Request) bool {
	held, ok := r.Body.(*unverifiedFormBody)
	return ok && held.refused.Load()
}

// headerPaidBEEFRoute reads a header-paid request on a row whose handler
// parses a BEEF (/broadcast) under the row's payload limit with the parse
// allowance, as a form on that row is read: a body the handler could never
// take whole is refused with 413 at the read, and one the node could never
// parse with 413 or 503 there, before any settlement, for a BRC-105, direct,
// BRC-121 or channel payment alike. Every other request keeps spec.
func headerPaidBEEFRoute(r *http.Request, spec brc31BodyRoute) brc31BodyRoute {
	row, ok := brc105MultipartRow(r)
	if !ok || !row.parsesBEEF || row.payloadLimit <= 0 || !(carriesOtherPayment(r) || carriesChannelHeaders(r)) {
		return spec
	}
	spec.route.MaxBody = min(spec.route.MaxBody, row.payloadLimit)
	spec.route.BEEFParse = true
	return spec
}

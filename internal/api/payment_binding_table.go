package api

import "net/http"

// paymentBindingRow describes how a BRC-105 payment on one paid route is bound
// to the request it pays for. The request path reads Multipart, innerType,
// recovery and offerCheck; the text fields record the rest for reviewers and
// for the completeness test (payment_binding_table_test.go).
//
// The bound form is what both transports of one @bsv/sdk 4.1.1 AuthFetch call
// produce identically (the recorded corpus in testdata/sdk411_corpus proves it):
// the method, the escaped path, the raw query, the authenticated Content-Type
// and the SHA-256 of the body the handler sees. For a multipart payment that
// body is the unwrapped body part (BRC-118 §4.5), never the outer form.
type paymentBindingRow struct {
	Method  string
	Pattern string
	// Bound names what a settled payment's recovery binding covers.
	Bound string
	// Unbound names what the binding leaves out on purpose, and why.
	Unbound string
	// Multipart reports whether BRC-118 multipart payments are accepted.
	Multipart bool
	// Replay is what an identical settled payment gets when presented again.
	Replay string

	innerType  brc105InnerType
	recovery   brc105RecoveryForm
	offerCheck func(s *Server, w http.ResponseWriter, r *http.Request, body []byte) bool
	// payloadLimit, when set, is the most body bytes the handler reads; a
	// paid request with a longer service payload is refused with 413 before
	// settlement (refuseOverBRC105Payload), as its unpaid request is before
	// the offer (offerCheck).
	payloadLimit int64
}

// brc105InnerType is the Content-Type a handler sees after the unwrap.
type brc105InnerType uint8

const (
	// innerTypeLiteral installs the body part's Content-Type as sent.
	innerTypeLiteral brc105InnerType = iota
	// innerTypeAuthenticated installs the type SDK 4.1.1 sends on the header
	// transport for the same call: the media type without parameters.
	innerTypeAuthenticated
)

// brc105RecoveryForm is how a recovery record names its request.
type brc105RecoveryForm uint8

const (
	// recoveryLiteral hashes the Content-Type as the handler sees it. Header
	// payments on every route keep this form, byte for byte as before.
	recoveryLiteral brc105RecoveryForm = iota
	// recoveryStorageV1 versions every storage record and reduces its type.
	recoveryStorageV1
	// recoveryMultipartV1 versions the records of multipart payments only,
	// so their larger payments are readable on recovery.
	recoveryMultipartV1
)

const brc105MultipartRecoveryVersion = "multipart-v1:"

const (
	boundTargetBody = "method, escaped path, raw query, authenticated Content-Type and SHA-256 of the body the handler sees (for multipart, the unwrapped body part)"
	boundTargetOnly = "method, escaped path and raw query; the request has no body"
	unboundShared   = "Content-Type parameters (SDK 4.1.1 drops them on the header transport) and the multipart boundary (fresh on every attempt). " +
		"The derivation prefix binds only the payer identity and the price: the quoted request shape is not recorded, so a paid retry " +
		"that differs from the quote is charged the route's price and served as sent"
	replayOneAttempt = "none: a payment buys one attempt. The used prefix is refused with 400 ERR_INVALID_DERIVATION_PREFIX, a duplicate " +
		"in flight with 409; an uncertain insertion (503 ERR_PAYMENT_OUTCOME_UNCERTAIN) is retried with the same payment and request and served once"
	replayStorage = "the saved result is replayed for the same payer, route, body and authenticated Content-Type (the query is not compared), " +
		"on either transport, while the result is kept; the storage work is never repeated"
)

var storageBound = "method, escaped path, raw query, authenticated Content-Type and SHA-256 of the JSON request the handler sees " +
	"(for multipart, the unwrapped body part); the price comes from that JSON; the record is versioned storage-v1"

// paymentBindingTable has one row per paid route. Fixed paths are looked up by
// method and path; templated patterns are listed for completeness and are
// never multipart.
var paymentBindingTable = []paymentBindingRow{
	{Method: http.MethodPost, Pattern: "/upload", Bound: storageBound,
		Unbound:   "Content-Type parameters, the multipart boundary, and the file bytes, which PUT /put carries later (pinned by the optional sha256)",
		Multipart: true, Replay: replayStorage, recovery: recoveryStorageV1},
	{Method: http.MethodPost, Pattern: "/renew", Bound: storageBound,
		Unbound:   "Content-Type parameters and the multipart boundary",
		Multipart: true, Replay: replayStorage + "; one renewal per payment", recovery: recoveryStorageV1},
	{Method: http.MethodPost, Pattern: "/broadcast", Bound: boundTargetBody,
		Unbound: unboundShared, Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeAuthenticated, recovery: recoveryMultipartV1, offerCheck: refuseUnservableBroadcast,
		payloadLimit: maxBroadcastBody},
	{Method: http.MethodPost, Pattern: "/data", Bound: boundTargetBody,
		Unbound: unboundShared + "; a POST is charged the node's /data price: topic prices apply only to GET and HEAD reads", Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeAuthenticated, recovery: recoveryMultipartV1, offerCheck: refuseUnservableEnvelope},
	{Method: http.MethodPost, Pattern: "/relay/q", Bound: boundTargetBody, Unbound: unboundShared, Replay: replayOneAttempt},
	{Method: http.MethodPost, Pattern: "/q/{id}", Bound: boundTargetBody, Unbound: unboundShared, Replay: replayOneAttempt},
	{Method: "*", Pattern: "/svc/{name}/... fixed price", Bound: "the side-car request scope: entry generation, method, escaped path, " +
		"raw query, forwarded headers and SHA-256 of the body", Unbound: "headers the side-car is not sent",
		Replay: replayOneAttempt},
	{Method: "*", Pattern: "/svc/{name}/... pricing=sidecar", Bound: "the side-car request scope, as for a fixed price; the prefix also " +
		"records the price the side-car named for that scope", Unbound: "headers the side-car is not sent", Replay: replayOneAttempt},
}

func init() {
	// Paid reads: GET and HEAD cannot carry a multipart payment (SDK 4.1.1
	// refuses them), so each is a header-only row.
	for _, pattern := range []string{"/status", "/stats", "/headers/tip", "/headers/range", "/tx/{txid}/beef", "/data",
		"/data/subscribe", "/overlay/lookup", "/topics", "/topics/{topic...}", "/identity/{pubkey}", "/mempool/watch",
		"/mempool/watch/history", "/mempool/watch/subscribe", "/content/{origin}", "/content/{origin}/{path...}"} {
		paymentBindingTable = append(paymentBindingTable, paymentBindingRow{Method: http.MethodGet, Pattern: pattern,
			Bound: boundTargetOnly, Unbound: unboundShared, Replay: replayOneAttempt})
	}
}

// paymentBindingRowFor is r's row among the fixed-path rows.
func paymentBindingRowFor(r *http.Request) (paymentBindingRow, bool) {
	for _, row := range paymentBindingTable {
		if row.Method == r.Method && row.Pattern == r.URL.Path {
			return row, true
		}
	}
	return paymentBindingRow{}, false
}

// brc105MultipartRow is r's row when that row accepts multipart payments.
// Recognition reads only the method and path: never the current price, the
// auth mode or the payment gate's state.
func brc105MultipartRow(r *http.Request) (paymentBindingRow, bool) {
	row, ok := paymentBindingRowFor(r)
	return row, ok && row.Multipart
}

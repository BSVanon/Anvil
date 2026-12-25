package api

import (
	"net/http"
	"strings"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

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
	// the offer (refuseBeforeBRC105Offer).
	payloadLimit int64
	// parsesBEEF marks a handler that parses its body as a BEEF. A signed
	// header-paid request on such a row is read under payloadLimit with the
	// parse allowance (boundBRC31Body), so every refusal of its size or
	// weight comes at the read, before any settlement, whatever the method.
	parsesBEEF bool
	// keepsShape, when set, decides whether an offer advertises multipart
	// for the quoted request: false for a request whose SDK 4.1.1 multipart
	// retry would hand the handler a different request (sdkFormKeepsShape).
	// Such an offer stays header-only; nil advertises every offer.
	keepsShape func(r *http.Request) bool
	// offerNeedsLargeRecord, when set, refuses any offer (503
	// ERR_PAYMENT_RECORDING) while the recovery store cannot take one record
	// of the largest multipart payment, as step 1 made /broadcast and POST
	// /data do. Other multipart rows then offer header-only, as before they
	// took forms (addBRC105Offer).
	offerNeedsLargeRecord bool
}

// brc105InnerType is the Content-Type a handler sees after the unwrap.
type brc105InnerType uint8

const (
	// innerTypeLiteral installs the body part's Content-Type as sent.
	innerTypeLiteral brc105InnerType = iota
	// innerTypeAuthenticated installs the type SDK 4.1.1 sends on the header
	// transport for the same call: the media type without parameters.
	innerTypeAuthenticated
	// innerTypeNeutral is innerTypeAuthenticated, except that an empty part
	// labelled application/octet-stream (SDK 4.1.1's label for an untyped
	// zero-byte body, which its header transport sends with no type) is
	// installed with no type. A side-car is forwarded the type, and its scope
	// hashes it, so the handler must see exactly the header transport's form.
	innerTypeNeutral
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

// The side-car rows bind the side-car request scope (bindSidecarRequest):
// what the side-car is asked to do. Its record is versioned multipart-v1 only
// for a multipart payment; sidecarRetry and matchesRequest read the scope
// under that tag, so either transport recovers the other's attempt.
var (
	sidecarFixedRow = paymentBindingRow{Method: "*", Pattern: "/svc/{name}/... fixed price",
		Bound: sidecarScopeBound, Unbound: sidecarUnbound, Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeNeutral, recovery: recoveryMultipartV1, keepsShape: sidecarKeepsShape}
	sidecarDynamicRow = paymentBindingRow{Method: "*", Pattern: "/svc/{name}/... pricing=sidecar",
		Bound:     sidecarScopeBound + "; the prefix also records the price the side-car named for that scope, which the paid retry is charged",
		Unbound:   sidecarUnbound + "; the side-car's current price: a paid retry is charged the price bound at the offer and is not quoted again",
		Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeNeutral, recovery: recoveryMultipartV1, keepsShape: sidecarKeepsShape}
)

const (
	sidecarScopeBound = "the side-car request scope: the entry's instance, name, upstream, base path and auth, the payer identity, " +
		"method, escaped path, raw query, the request headers the side-car is forwarded (Content-Type among them, as the " +
		"header transport sends it) and SHA-256 of the body; the offer's prefix is bound to that scope in the entry's current generation"
	sidecarUnbound = "headers the side-car is not sent, and the multipart boundary. A retry that is not the quoted request " +
		"(another scope or generation) is refused before settlement, on both transports, as on the header transport before"
)

// paymentBindingTable has one row per paid route. Fixed paths are looked up by
// method and path, /q/{id} by its one templated segment and the side-car rows
// by the matched entry. The paid GET rows are never multipart.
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
		payloadLimit: maxBroadcastBody, parsesBEEF: true, offerNeedsLargeRecord: true},
	{Method: http.MethodPost, Pattern: "/data", Bound: boundTargetBody,
		Unbound: unboundShared + "; a POST is charged the node's /data price: topic prices apply only to GET and HEAD reads", Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeAuthenticated, recovery: recoveryMultipartV1, offerCheck: refuseUnservableEnvelope,
		offerNeedsLargeRecord: true},
	{Method: http.MethodPost, Pattern: "/relay/q", Bound: boundTargetBody,
		Unbound:   unboundShared + "; the relay request JSON (destination, inner type, inner body and headers) is bound as bytes and never read for the binding",
		Multipart: true, Replay: replayOneAttempt,
		innerType: innerTypeAuthenticated, recovery: recoveryMultipartV1},
	{Method: http.MethodPost, Pattern: "/q/{id}", Bound: boundTargetBody,
		Unbound: unboundShared + "; the toll quote header and the queue's toll are checked by the queue, not bound", Multipart: true,
		Replay: replayOneAttempt, innerType: innerTypeAuthenticated, recovery: recoveryMultipartV1,
		offerCheck: refuseUnservableQueueMessage, keepsShape: bodyKeepsShape},
	sidecarFixedRow,
	sidecarDynamicRow,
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

// paymentBindingRowFor is r's row: a side-car request's (the entry
// serveSidecar matched, by its pricing kind), else the row of r's method and
// path, a templated segment ({id}) matching one escaped path segment.
func paymentBindingRowFor(r *http.Request) (paymentBindingRow, bool) {
	if entry, ok := sidecarEntryOf(r); ok {
		if entry.Pricing == sidecar.PricingSidecar {
			return sidecarDynamicRow, true
		}
		return sidecarFixedRow, true
	}
	for _, row := range paymentBindingTable {
		if row.Method == r.Method && (row.Pattern == r.URL.Path || bindingPatternMatches(row.Pattern, r.URL.EscapedPath())) {
			return row, true
		}
	}
	return paymentBindingRow{}, false
}

// bindingPatternMatches matches a pattern with single-segment wildcards
// ({id}) against an escaped path, segment by segment, as the mux does.
func bindingPatternMatches(pattern, escapedPath string) bool {
	if !strings.Contains(pattern, "{") || strings.Contains(pattern, "...") {
		return false
	}
	want, got := strings.Split(pattern, "/"), strings.Split(escapedPath, "/")
	if len(want) != len(got) {
		return false
	}
	for i, segment := range want {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			if got[i] == "" {
				return false
			}
		} else if segment != got[i] {
			return false
		}
	}
	return true
}

// brc105MultipartRow is r's row when that row accepts multipart payments.
// Recognition reads only the method, the path and, for a side-car, the
// entry serveSidecar matched: never the current price, the auth mode or the
// payment gate's state. Both side-car rows accept multipart, so a change of
// pricing kind between an offer and its retry changes nothing here.
//
// GET and HEAD are never multipart (SDK 4.1.1 refuses to send a form on
// them), on a side-car row too.
func brc105MultipartRow(r *http.Request) (paymentBindingRow, bool) {
	row, ok := paymentBindingRowFor(r)
	return row, ok && row.Multipart && r.Method != http.MethodGet && r.Method != http.MethodHead
}

package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth/utils"
)

// certificateCheckRetryAfter is the Retry-After on an unchecked
// certificate's refusal: the gate's least interval between two revocation
// checks of one certificate (certgate.UncheckedRetryInterval).
var certificateCheckRetryAfter = strconv.Itoa(int(certgate.UncheckedRetryInterval / time.Second))

func init() {
	config.RegisterPaidRouteCatalog(CertificatePayablePath)
}

// CertificatePayablePath reports whether path may be listed in
// [certgate.payments] paths: a priced catalog route's path, or a concrete
// path one of the catalog's templated paths matches, as endpoint_prices keys.
func CertificatePayablePath(path string) bool {
	if path == "" || !strings.HasPrefix(path, "/") {
		return false
	}
	mux, patterns := paidCatalogMux()
	for pattern := range patterns {
		method, catalogPath, _ := strings.Cut(pattern, " ")
		if catalogPath == path {
			return true
		}
		_, matched := mux.Handler(&http.Request{Method: method, URL: &url.URL{Path: path}})
		if matched == pattern {
			return true
		}
	}
	return false
}

// paidCatalogMux holds one pattern per priced catalog entry, whatever its
// availability, so request and configuration matching use the server's own
// pattern rules. Free entries are never certificate-gated paid routes.
func paidCatalogMux() (*http.ServeMux, map[string]struct{}) {
	paidEndpointsMu.Lock()
	defer paidEndpointsMu.Unlock()
	mux := http.NewServeMux()
	patterns := make(map[string]struct{}, len(paidEndpoints))
	for _, e := range paidEndpoints {
		pattern := e.Method + " " + e.Path
		if _, seen := patterns[pattern]; e.free || seen {
			continue
		}
		patterns[pattern] = struct{}{}
		mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
	}
	return mux, patterns
}

// paymentCertificatePolicy is [certgate.payments]: the paid routes whose
// payment step first requires a current certgate admission. Nil is off.
type paymentCertificatePolicy struct {
	gate      *certgate.Gate
	states    admissionStates
	paths     map[string]struct{}
	listed    []string
	mux       *http.ServeMux
	requested []byte
	// operator reports a node operator BRC-31 identity, exempt from the
	// certificate step on every gated route as storage's operator is.
	operator func(identity string) bool
	// settled reports a request on a multipart-capable route whose BRC-105
	// payment is the node's recorded attempt for exactly this request and
	// payer, so the payment step completes that one attempt (no-refund
	// rule). admitStorage consults it for a priced storage request, admit
	// for /broadcast and POST /data.
	settled func(*http.Request) bool
}

// admissionStates is the gate's AdmissionState, the one decision a gated
// request needs.
type admissionStates interface {
	AdmissionState(ctx context.Context, identity string) certgate.AdmissionState
}

// certificateDecidedKey marks a request whose certificate step already ran
// and let it through, so the step runs once per request.
type certificateDecidedKey struct{}

func newPaymentCertificatePolicy(admission CertificateAdmission) *paymentCertificatePolicy {
	if len(admission.PaymentPaths) == 0 {
		return nil
	}
	mux, _ := paidCatalogMux()
	p := &paymentCertificatePolicy{gate: admission.Gate, paths: map[string]struct{}{}, mux: mux}
	if admission.Gate != nil {
		p.states = admission.Gate
	}
	for _, path := range admission.PaymentPaths {
		if _, dup := p.paths[path]; !dup {
			p.paths[path] = struct{}{}
			p.listed = append(p.listed, path)
		}
	}
	sort.Strings(p.listed)
	if p.gate != nil {
		p.requested = requestedCertificateJSON(p.gate.RequestedCertificates())
	}
	return p
}

// requestedCertificateJSON is the BRC-103 requested set in its wire shape,
// certifiers sorted so every refusal carries the same bytes.
func requestedCertificateJSON(set *utils.RequestedCertificateSet) []byte {
	sort.Slice(set.Certifiers, func(i, j int) bool {
		return bytes.Compare(set.Certifiers[i].Compressed(), set.Certifiers[j].Compressed()) < 0
	})
	raw, err := json.Marshal(set)
	if err != nil {
		return nil
	}
	return raw
}

// gates reports whether r is on a gated path: its own path is listed, or
// the catalog pattern it matches is. The pattern is matched on r's own URL,
// raw (escaped) path included, exactly as the server's mux routes it.
func (p *paymentCertificatePolicy) gates(r *http.Request) bool {
	if p == nil {
		return false
	}
	if _, ok := p.paths[r.URL.Path]; ok {
		return true
	}
	_, pattern := p.mux.Handler(&http.Request{Method: r.Method, URL: r.URL})
	if _, path, ok := strings.Cut(pattern, " "); ok {
		_, gated := p.paths[path]
		return gated
	}
	return false
}

// refuse answers a gated request that may not reach the payment step and
// reports whether it did. It runs before any payment challenge or
// settlement, so a refused caller is never asked to pay and never pays.
func (p *paymentCertificatePolicy) refuse(w http.ResponseWriter, r *http.Request) bool {
	_, ok := p.admit(w, r)
	return !ok
}

// admit is refuse for a caller that goes on with the request: ok is false
// when it answered w. The returned request is marked decided, so a later
// payment step on it does not decide again.
func (p *paymentCertificatePolicy) admit(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	// On /broadcast and POST /data, as on storage, a payment's recorded
	// attempt may finish: the gate admits before it prices, so the exception
	// is decided here.
	_, multipart := brc105MultipartRow(r)
	return p.decide(w, r, multipart && !isBRC105StorageRequest(r))
}

// admitStorage is admit for a storage upload or renewal at price. A priced
// one whose payment is the node's recorded attempt for this exact request
// and payer goes on to the payment step without a current admission: a
// started attempt may finish (the attempt the payment bought). A zero price
// takes no payment step, so it gets no such exception.
func (p *paymentCertificatePolicy) admitStorage(w http.ResponseWriter, r *http.Request, price int64) (*http.Request, bool) {
	return p.decide(w, r, price > 0)
}

func (p *paymentCertificatePolicy) decide(w http.ResponseWriter, r *http.Request, recordedAttempt bool) (*http.Request, bool) {
	if !p.gates(r) || r.Context().Value(certificateDecidedKey{}) != nil {
		return r, true
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "This route requires BRC-31 authentication.")
		return r, false
	}
	decided := r.WithContext(context.WithValue(r.Context(), certificateDecidedKey{}, true))
	caller := hex.EncodeToString(identity.Compressed())
	if p.operator != nil && p.operator(caller) {
		return decided, true
	}
	state := certgate.AdmissionMissing
	if p.states != nil {
		state = p.states.AdmissionState(r.Context(), caller)
	}
	if state == certgate.AdmissionCurrent || (recordedAttempt && p.settled != nil && p.settled(r)) {
		return decided, true
	}
	p.writeRefusal(w, state)
	return r, false
}

func (p *paymentCertificatePolicy) writeRefusal(w http.ResponseWriter, state certgate.AdmissionState) {
	switch state {
	case certgate.AdmissionRevoked:
		writeCodedError(w, http.StatusForbidden, "ERR_CERTIFICATE_REVOKED", "The presented certificate has been revoked.")
	case certgate.AdmissionUnchecked:
		w.Header().Set("Retry-After", certificateCheckRetryAfter)
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_CERTIFICATE_CHECK_UNAVAILABLE", "The certificate revocation check is unavailable.")
	default:
		p.writeRequired(w)
	}
}

func (p *paymentCertificatePolicy) writeRequired(w http.ResponseWriter) {
	const description = "A valid certificate is required."
	body := map[string]any{
		"status": "error", "code": "ERR_CERTIFICATE_REQUIRED",
		"description": description, "error": description,
	}
	if p.requested != nil {
		body["requestedCertificates"] = json.RawMessage(p.requested)
	}
	writeJSON(w, http.StatusForbidden, body)
}

// wrap is the certificate step alone, for a read route on a node with no
// payment gate: the route is still gated.
func (p *paymentCertificatePolicy) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p.refuse(w, r) {
			return
		}
		next(w, r)
	}
}

// annotate marks the discovery entries whose catalog path is gated. A
// concrete gated path is not a catalog entry and is not listed.
func (p *paymentCertificatePolicy) annotate(entries []map[string]interface{}) {
	if p == nil {
		return
	}
	for _, entry := range entries {
		if path, _ := entry["path"].(string); path != "" {
			if _, gated := p.paths[path]; gated {
				entry["certificate_required"] = true
			}
		}
	}
}

// bindPaymentCertificates installs [certgate.payments] on the server and its
// payment gate before any route is mounted.
func (s *Server) bindPaymentCertificates() {
	s.usePaymentCertificates(newPaymentCertificatePolicy(s.certificateGate))
}

// usePaymentCertificates installs p, exempting the node operator's BRC-31
// identities and letting a storage payment's recorded attempt finish.
func (s *Server) usePaymentCertificates(p *paymentCertificatePolicy) {
	if p != nil {
		p.operator = s.admin.hasKey
		p.settled = s.paymentGate.holdsSettledPayment
	}
	s.paymentCertificates = p
	if s.paymentGate != nil {
		s.paymentGate.certificates = p
	}
}

// holdsSettledPayment reports a request on a multipart-capable route
// (storage upload or renewal, /broadcast, POST /data) whose BRC-105 payment is
// the node's recorded attempt for this exact request, by
// the same checks the payment step makes before it serves a retry
// (serveBRC105): the price binding, the prefix held as used by this
// transaction, a recovery record bound to this request and not expired,
// and the prefix claimed by this authenticated payer. A legacy record with
// no request binding cannot establish the original request: no exception.
// The payment step then completes that attempt; it never settles a second
// payment.
func (pg *PaymentGate) holdsSettledPayment(r *http.Request) bool {
	if _, multipart := brc105MultipartRow(r); pg == nil || pg.brc105 == nil || !multipart {
		return false
	}
	if !isBRC105StorageRequest(r) && pg.priceForPath(r.URL.Path) <= 0 {
		return false // a zero price takes no payment step (admitStorage's rule)
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		return false
	}
	payment, err := parseBRC105RequestPayment(r)
	if err != nil || !pg.brc105.prefixes.matchesBinding(payment.DerivationPrefix, brc105BindingOf(r)) {
		return false
	}
	parsed := parseBRC105Transaction(payment.Transaction)
	if parsed == nil {
		return false
	}
	txid := parsed.Subject.String()
	_, record, ok := pg.brc105StoredAttempt(r, payment.DerivationPrefix, txid)
	if !ok || record.Request == "" {
		return false
	}
	tag, err := pg.brc105IdentityTag(r.Context(), identity)
	return err == nil && pg.brc105.prefixes.claimedBy(payment.DerivationPrefix, tag, txid)
}

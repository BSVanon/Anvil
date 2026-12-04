package api

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

// The owner relay (internal/relay): POST /relay/q posts a body to a public
// queue on another host, https://<host>[:port]/q/<id>, so the destination sees
// this node's address and not the client's. The route is BRC-31 only, for an
// admitted identity. The destination, the inner content
// type, the inner body (base64) and the pass-through headers all travel in the
// signed JSON request and stay unread. The outer X-Bsv-Payment alone pays the
// relay node after free allowance; after an attempt the answer is HTTP 200 with the
// destination's status, content type, body and payment answer headers in a
// JSON envelope, so a payment header never reaches the HTTP response of this
// node. Payment values pass through unread. Neither the destination nor the
// body is ever logged, counted or echoed.

const (
	// relayEnvelopeSlack is what the signed JSON takes beyond the base64 body:
	// the destination, the content type and the headers.
	relayEnvelopeSlack = 16 << 10

	// maxRelayBRC31Body is the BRC-31 body bound of the route: the base64 of
	// the body ceiling, which relay.max_body_bytes may only lower, plus the
	// envelope slack.
	maxRelayBRC31Body = int64((config.RelayBodyCeiling+2)/3*4 + relayEnvelopeSlack)
)

// relayBRC31Bound is the body bound for a relay.max_body_bytes setting: the
// base64 of the setting plus the envelope slack.
func relayBRC31Bound(maxBodyBytes int) int64 {
	return int64((maxBodyBytes+2)/3*4 + relayEnvelopeSlack)
}

// relayRequest is the signed JSON body of POST /relay/q.
type relayRequest struct {
	To          string            `json:"to"`
	ContentType string            `json:"contentType"`
	Body        string            `json:"body"`
	Headers     map[string]string `json:"headers"`
}

// relayAnswer is the 200 envelope of a relay attempt.
type relayAnswer struct {
	Status      int               `json:"status"`
	ContentType string            `json:"contentType"`
	Body        string            `json:"body"`
	Headers     map[string]string `json:"headers"`
}

var (
	relaysSent = counters.Register(counters.Spec{
		Name: "relays_sent",
		Help: "owner relays that reached a destination and returned its answer (operator only)",
	})
	relaysRefused = counters.Register(counters.Spec{
		Name: "relays_refused",
		Help: "owner relays refused or failed after BRC-31 admission: a refused request, a busy or rate-limited owner, or a failed destination (operator only)",
	})
	relaysAllowanceRefused = counters.Register(counters.Spec{
		Name: "relays_allowance_refused",
		Help: "owner relays refused because a free hourly allowance was spent (operator only)",
	})
	relaysHostLimitRefused = counters.Register(counters.Spec{
		Name: "relays_host_limit_refused",
		Help: "owner relays refused because a destination host reached its rate limit (operator only)",
	})
)

// relaySlot holds what SetRelay installs.
type relaySlot struct{ p atomic.Pointer[relay.Relay] }

// SetRelay installs the owner relay. Nil turns POST /relay/q off: it answers
// ERR_RELAY_DISABLED.
func (s *Server) SetRelay(r *relay.Relay) { s.relay.p.Store(r) }

// relayRouteBound sizes the BRC-31 body bound of POST /relay/q from the
// current relay.max_body_bytes; any other route keeps spec.
func (s *Server) relayRouteBound(mux *http.ServeMux, r *http.Request, spec brc31BodyRoute) brc31BodyRoute {
	rel := s.relayOrNil()
	if rel == nil {
		return spec
	}
	if _, pattern := mux.Handler(r); pattern == "POST /relay/q" {
		spec.route.MaxBody = relayBRC31Bound(rel.MaxBodyBytes())
	}
	return spec
}

func (s *Server) relayOrNil() *relay.Relay { return s.relay.p.Load() }

func (s *Server) registerRelayRoutes(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST /relay/q", http.HandlerFunc(s.handleRelayQueue))
}

func (s *Server) mountRelayRoutes(wrapped http.Handler) {
	s.mux.Handle("/relay/q", wrapped)
}

func (s *Server) handleRelayQueue(w http.ResponseWriter, r *http.Request) {
	rel := s.relayOrNil()
	if rel == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_RELAY_DISABLED", "The owner relay is not enabled on this node.")
		return
	}
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return
	}
	owner := hex.EncodeToString(identity.Compressed())
	if !s.senderCertificateAllowed(r.Context(), owner) {
		relaysRefused.Inc()
		writeCodedError(w, http.StatusForbidden, "ERR_RELAY_NOT_ADMITTED", "The relay identity is not admitted.")
		return
	}
	if store := s.queueStore(); store != nil && store.OwnerSuspended(owner) {
		relaysRefused.Inc()
		writeCodedError(w, http.StatusForbidden, "ERR_OWNER_SUSPENDED", "The owner is suspended.")
		return
	}
	// Parse and validate the whole request before anything is spent.
	req, ok := s.readRelayRequest(w, r, rel)
	if !ok {
		return
	}
	release, ok := rel.Acquire(owner)
	if !ok {
		relaysRefused.Inc()
		w.Header().Set("Retry-After", "1")
		writeCodedError(w, http.StatusTooManyRequests, "ERR_RELAY_BUSY", "Too many relays are in flight. Please retry later.")
		return
	}
	defer release()
	if ok, wait := rel.Allow(owner); !ok {
		relaysRefused.Inc()
		seconds := int64((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.FormatInt(max(seconds, 1), 10))
		writeCodedError(w, http.StatusTooManyRequests, "ERR_RELAY_RATE_LIMITED", "Too many relays. Please retry later.")
		return
	}
	address := clientkey.Key(clientIP(r, s.messageboxLimiter.trustProxy, s.messageboxLimiter.trustHops))
	if isBRC105Payment(r.Header.Get(HeaderBSVPayment)) {
		releaseHost, code, wait, ok := rel.ReservePaid(req.Destination)
		if !ok {
			relaysRefused.Inc()
			relaysHostLimitRefused.Inc()
			w.Header().Set("Retry-After", retryAfterHeader(wait))
			writeCodedError(w, http.StatusTooManyRequests, code, "The relay destination is busy. Please retry later.")
			return
		}
		paid := false
		defer func() {
			if !paid {
				releaseHost()
			}
		}()
		paid = s.servePaidRelay(w, r, rel, req)
		return
	}
	if code, wait, ok := rel.Admit(address, owner, req.Destination); !ok {
		relaysRefused.Inc()
		if code == "ERR_RELAY_HOST_BUSY" {
			relaysHostLimitRefused.Inc()
			w.Header().Set("Retry-After", retryAfterHeader(wait))
			writeCodedError(w, http.StatusTooManyRequests, code, "The relay destination is busy. Please retry later.")
			return
		}
		relaysAllowanceRefused.Inc()
		if s.issueRelayPayment(w, r, rel) {
			return
		}
		w.Header().Set("Retry-After", retryAfterHeader(wait))
		writeCodedError(w, http.StatusTooManyRequests, code, "The free relay allowance is spent. Please retry later.")
		return
	}
	s.forwardRelay(w, r, rel, req)
}

func (s *Server) issueRelayPayment(w http.ResponseWriter, r *http.Request, rel *relay.Relay) bool {
	pg := s.paymentGate
	if pg == nil || pg.brc105 == nil {
		return false
	}
	node := pg.nodePayee(r.URL.Path)
	if node == nil || node.AmountSats != rel.PriceSats() {
		return false
	}
	offered, err := pg.addBRC105Offer(w, r)
	if err != nil {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment store is unavailable.")
		return true
	}
	if !offered {
		return false
	}
	w.Header().Del("Retry-After")
	writeCodedError(w, http.StatusPaymentRequired, codePaymentRequired, "The free relay allowance is spent; a BRC-105 payment buys one relay attempt.")
	return true
}

func (s *Server) servePaidRelay(w http.ResponseWriter, r *http.Request, rel *relay.Relay, req relay.Request) bool {
	pg := s.paymentGate
	if pg == nil || pg.brc105 == nil {
		writeCodedError(w, http.StatusBadRequest, "ERR_BRC105_UNAVAILABLE", "BRC-105 relay payment is unavailable.")
		return false
	}
	node := pg.nodePayee(r.URL.Path)
	if node == nil || node.AmountSats != rel.PriceSats() {
		writeCodedError(w, http.StatusServiceUnavailable, "ERR_RELAY_PAYMENT_UNAVAILABLE", "The relay payment price is unavailable.")
		return false
	}
	paid := false
	pg.serveBRC105(w, r, func(paidW http.ResponseWriter, paidRequest *http.Request) {
		paid = true
		s.forwardRelay(paidW, paidRequest, rel, req)
	}, []Payee{*node})
	return paid
}

func (s *Server) forwardRelay(w http.ResponseWriter, r *http.Request, rel *relay.Relay, req relay.Request) {
	resp, err := rel.Forward(r.Context(), req)
	if err != nil {
		relaysRefused.Inc()
		writeRelayError(w, err)
		return
	}
	relaysSent.Inc()
	answer := relayAnswer{
		Status:      resp.Status,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        base64.StdEncoding.EncodeToString(resp.Body),
		Headers:     map[string]string{},
	}
	for name, values := range resp.Header {
		if lower := strings.ToLower(name); lower != "content-type" {
			answer.Headers[lower] = strings.Join(values, ", ")
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, answer)
}

func retryAfterHeader(wait time.Duration) string {
	seconds := int64((wait + time.Second - 1) / time.Second)
	return strconv.FormatInt(max(seconds, 1), 10)
}

// readRelayRequest reads and validates the signed JSON: its size, the
// destination's syntax, the content type, the headers and the decoded body.
// It writes the refusal and returns false when any check fails.
func (s *Server) readRelayRequest(w http.ResponseWriter, r *http.Request, rel *relay.Relay) (relay.Request, bool) {
	limit := relayBRC31Bound(rel.MaxBodyBytes())
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		relaysRefused.Inc()
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY", "The relay body could not be read.")
		return relay.Request{}, false
	}
	if int64(len(raw)) > limit {
		relaysRefused.Inc()
		writeRelayError(w, relay.ErrBodyTooLarge)
		return relay.Request{}, false
	}
	var in relayRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		relaysRefused.Inc()
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY", "The relay body is not the expected JSON.")
		return relay.Request{}, false
	}
	inner, err := base64.StdEncoding.DecodeString(in.Body)
	if err != nil {
		relaysRefused.Inc()
		writeCodedError(w, http.StatusBadRequest, "ERR_INVALID_RELAY_BODY", "The relay body is not valid base64.")
		return relay.Request{}, false
	}
	req := relay.Request{Destination: in.To, Body: inner, ContentType: in.ContentType}
	if len(inner) > rel.MaxBodyBytes() {
		err = relay.ErrBodyTooLarge
	} else if _, err = relay.ParseDestination(in.To); err == nil {
		if err = relay.ValidateContentType(in.ContentType); err == nil {
			req.Header, err = relay.ValidateHeaders(in.Headers)
		}
	}
	if err != nil {
		relaysRefused.Inc()
		writeRelayError(w, err)
		return relay.Request{}, false
	}
	return req, true
}

func init() {
	RegisterService(ServiceDef{
		Name: "owner_relay", Key: "relay.enabled", Public: true,
		Summary: "owner relay: POST /relay/q posts a body to a public queue on another host for an admitted identity, with a free allowance and paid fallback",
		On:      func(e *FeatureEnv) bool { return e.Srv.relayOrNil() != nil && e.Srv.messageboxBRC31 },
		Detail: func(e *FeatureEnv) map[string]any {
			detail := map[string]any{"access": "POST /relay/q", "answer": "json envelope"}
			if rel := e.Srv.relayOrNil(); rel != nil {
				detail["max_body_bytes"] = rel.MaxBodyBytes()
			}
			if e.Srv.messageboxBRC31 {
				detail["owner_routes"] = "brc31"
			}
			return detail
		},
	})
}

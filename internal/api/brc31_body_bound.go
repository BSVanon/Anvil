package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

const (
	maxBRC31DefaultBody   int64 = 64 << 10
	maxBRC31HandshakeBody int64 = 64 << 10
	maxAdminBRC31TxBody   int64 = 32 << 20

	// brc31BodyExpansion covers the live request-body copies held by the
	// bounding wrapper, go-bsv-middleware and the transaction handler. The
	// calibration test first read 59,138,048 to 59,146,240 bytes of peak
	// heap-in-use growth for an 8,388,608-byte BRC-31 body (7.05x at the high
	// end), garbage the collector had not freed yet included; eight bytes of
	// reservation per body byte rounds up. It now measures the copies held live
	// (about 50.3 MB, 6.0x) and fails above 6.5x, so a request path that holds
	// one more copy fails it before the reservation is reached.
	brc31BodyExpansion int64 = 8
)

type brc31BodyRoute struct {
	route routeguard.Route
	json  bool
}

func brc31JSONRoute(max int64) brc31BodyRoute {
	return brc31BodyRoute{
		route: routeguard.Route{MaxBody: max, Expansion: brc31BodyExpansion, ReadTimeout: routeguard.JSONReadTimeout},
		json:  true,
	}
}

func brc31TxRoute(jsonBody bool) brc31BodyRoute {
	return brc31BodyRoute{
		route: routeguard.Route{MaxBody: maxAdminBRC31TxBody, Expansion: brc31BodyExpansion, ReadTimeout: routeguard.BEEFReadTimeout},
		json:  jsonBody,
	}
}

// brc31BodyRoutes is deliberately explicit. The completeness test compares it
// with every method pattern recorded while building the authenticated sub-mux,
// so a new authenticated route cannot silently inherit the fallback cap.
var brc31BodyRoutes = map[string]brc31BodyRoute{
	"GET /status":                              brc31JSONRoute(maxBRC31DefaultBody),
	"GET /stats":                               brc31JSONRoute(maxBRC31DefaultBody),
	"GET /headers/tip":                         brc31JSONRoute(maxBRC31DefaultBody),
	"GET /headers/range":                       brc31JSONRoute(maxBRC31DefaultBody),
	"GET /tx/{txid}/beef":                      brc31JSONRoute(maxBRC31DefaultBody),
	"GET /data":                                brc31JSONRoute(maxBRC31DefaultBody),
	"GET /data/subscribe":                      brc31JSONRoute(maxBRC31DefaultBody),
	"POST /data":                               brc31JSONRoute(maxBRC31DefaultBody),
	"POST /broadcast":                          brc31TxRoute(false),
	"GET /overlay/lookup":                      brc31JSONRoute(maxBRC31DefaultBody),
	"GET /topics":                              brc31JSONRoute(maxBRC31DefaultBody),
	"GET /topics/{topic...}":                   brc31JSONRoute(maxBRC31DefaultBody),
	"GET /identity/{pubkey}":                   brc31JSONRoute(maxBRC31DefaultBody),
	"GET /mempool/watch":                       brc31JSONRoute(maxBRC31DefaultBody),
	"GET /mempool/watch/history":               brc31JSONRoute(maxBRC31DefaultBody),
	"GET /mempool/watch/subscribe":             brc31JSONRoute(maxBRC31DefaultBody),
	"POST /.well-known/auth":                   brc31JSONRoute(maxBRC31HandshakeBody),
	"POST /sendMessage":                        brc31JSONRoute(maxSendMessageBody),
	"POST /listMessages":                       brc31JSONRoute(maxMessageboxJSONBody),
	"POST /acknowledgeMessage":                 brc31JSONRoute(maxMessageboxJSONBody),
	"POST /messages/session":                   brc31JSONRoute(maxBRC31DefaultBody),
	"GET /permissions/quote":                   brc31JSONRoute(maxBRC31DefaultBody),
	"POST /member/requestSyncResponse":         brc31JSONRoute(routeguard.GASPRoute.MaxBody),
	"POST /member/requestForeignGASPNode":      brc31JSONRoute(routeguard.GASPRoute.MaxBody),
	"POST /messages/home":                      brc31JSONRoute(maxPrivateHomeBody),
	"GET /messages/home":                       brc31JSONRoute(maxBRC31DefaultBody),
	"POST /gateway/sites":                      brc31JSONRoute(gateway.MaxRegistrationBody),
	"DELETE /gateway/sites/{domain}":           brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/adverts":                       brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/adverts/revoke":               brc31JSONRoute(maxAdvertRevokeBody),
	"GET /admin/node":                          brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/settings":                      brc31JSONRoute(maxBRC31DefaultBody),
	"PATCH /admin/settings":                    brc31JSONRoute(maxAdminJSONBody),
	"POST /admin/restart":                      brc31JSONRoute(maxAdminJSONBody),
	"POST /admin/wallet/withdraw":              brc31JSONRoute(maxAdminJSONBody),
	"POST " + adminWalletDepositPath:           brc31JSONRoute(MaxWalletDepositBody),
	"GET /admin/sites":                         brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/sites":                        brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/sites/{entry}":              brc31JSONRoute(maxAdminJSONBody),
	"PUT /admin/sites/{entry}/pin":             brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/sites/{entry}/pin":          brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/sites/{entry}/scope":           brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/sites/{entry}/dns":             brc31JSONRoute(maxBRC31DefaultBody),
	"PUT /admin/sites/{entry}/scope-limits":    brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/sites/{entry}/scope-limits": brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/sidecars":                      brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/sidecars":                     brc31JSONRoute(sidecar.MaxInputBytes),
	"PUT /admin/sidecars/{name}":               brc31JSONRoute(sidecar.MaxInputBytes),
	"DELETE /admin/sidecars/{name}":            brc31JSONRoute(sidecar.MaxInputBytes),
	"GET /admin/peers":                         brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/peers":                        brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/peers":                      brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/peers/{identity}":           brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/upgrade":                       brc31JSONRoute(maxBRC31DefaultBody),
	"PATCH /admin/upgrade":                     brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/doctor":                        brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/doctor/overlay-completion":     brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/doctor/overlay-completion":    brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/topics":                        brc31JSONRoute(maxBRC31DefaultBody),
	"PUT /admin/topics/{manager}":              brc31JSONRoute(maxBRC31DefaultBody),
	"DELETE /admin/topics/{manager}":           brc31JSONRoute(maxBRC31DefaultBody),
	"PUT /admin/tx/{txid}":                     brc31TxRoute(false),
	"POST /admin/tx":                           brc31TxRoute(true),
	"GET /admin/tx/{txid}":                     brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/tx":                            brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/boxes":                         brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/boxes/suspend":                brc31JSONRoute(maxAdminJSONBody),
	"POST /admin/boxes/resume":                 brc31JSONRoute(maxAdminJSONBody),
	"POST /admin/alerts/test":                  brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/watch":                         brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/watch/ack":                    brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/push":                          brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/push/remove":                  brc31JSONRoute(maxAdminJSONBody),
	"GET /admin/ohttp":                         brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/ohttp/rotate":                 brc31JSONRoute(maxAdminJSONBody),
	"POST /queues/create":                      brc31JSONRoute(maxQueueOwnerBody),
	"POST /queues/rotate":                      brc31JSONRoute(maxQueueOwnerBody),
	"POST /queues/revoke":                      brc31JSONRoute(maxQueueOwnerBody),
	"POST /queues/list":                        brc31JSONRoute(maxQueueOwnerBody),
	"POST /queues/options":                     brc31JSONRoute(maxQueueOwnerBody),
	"POST /q/{id}":                             {route: routeguard.Route{MaxBody: int64(capbox.MaxBodyBytes), Expansion: brc31BodyExpansion, ReadTimeout: routeguard.JSONReadTimeout}},
	"POST /pools/create":                       brc31JSONRoute(maxPoolSmallBody),
	"POST /pools/publish":                      brc31JSONRoute(maxPoolOwnerBody),
	"POST /pools/list":                         brc31JSONRoute(maxPoolSmallBody),
	"POST /pools/remove":                       brc31JSONRoute(maxPoolSmallBody),
	"POST /pools/delete":                       brc31JSONRoute(maxPoolSmallBody),
	"POST /pools/fallback":                     brc31JSONRoute(maxPoolOwnerBody),
	"POST /feeds/create":                       brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/list":                         brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/delete":                       brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/issue":                        brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/revoke":                       brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/rotate":                       brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/members":                      brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/post":                         brc31JSONRoute(maxFeedPostBody),
	"POST /feeds/posts":                        brc31JSONRoute(maxFeedOwnerBody),
	"POST /feeds/unpost":                       brc31JSONRoute(maxFeedOwnerBody),
	"POST /registerDevice":                     brc31JSONRoute(maxPushOwnerBody),
	"POST /unregisterDevice":                   brc31JSONRoute(maxPushOwnerBody),
	"GET /devices":                             brc31JSONRoute(maxBRC31DefaultBody),
	"POST /relay/q":                            {route: routeguard.Route{MaxBody: maxRelayBRC31Body, Expansion: brc31BodyExpansion, ReadTimeout: routeguard.JSONReadTimeout}},
	"GET /find":                                brc31JSONRoute(maxBRC31DefaultBody),
	"GET /list":                                brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/storage":                       brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/storage/files":                 brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/storage/upload":               brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/storage/delete":               brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/storage/blocklist":             brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/storage/blocklist":            brc31JSONRoute(maxBRC31DefaultBody),
	"DELETE /admin/storage/blocklist/{sha256}": brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/storage/pull":                 brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/channels":                      brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/channels/{id}":                 brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/channels/{id}/close":          brc31JSONRoute(maxBRC31DefaultBody),
	"POST /admin/channels/{id}/return":         brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/brc105/recovery":               brc31JSONRoute(maxBRC31DefaultBody),
	"GET /admin/topic-rules":                   brc31JSONRoute(maxBRC31DefaultBody),
	"PUT /admin/topic-rules":                   brc31JSONRoute(maxAdminJSONBody),
	"DELETE /admin/topic-rules":                brc31JSONRoute(maxBRC31DefaultBody),
	"DELETE /admin/brc105/recovery/{id}":       brc31JSONRoute(maxBRC31DefaultBody),
	"POST /upload":                             brc31JSONRoute(maxBRC31DefaultBody),
	"POST /renew":                              brc31JSONRoute(maxBRC31DefaultBody),
	// Side-car routes for auth=brc31 entries (sidecarBRC31Patterns,
	// sidecar_brc31.go). Listed here so the table stays complete; the cap
	// that applies is the entry's own max_body_bytes, set per request by
	// sidecarBRC31BodyRoute.
	"GET /svc/":    sidecarBRC31Body,
	"POST /svc/":   sidecarBRC31Body,
	"PUT /svc/":    sidecarBRC31Body,
	"PATCH /svc/":  sidecarBRC31Body,
	"DELETE /svc/": sidecarBRC31Body,
}

func brc31RouteFor(mux *http.ServeMux, r *http.Request) brc31BodyRoute {
	_, pattern := mux.Handler(r)
	if route, ok := brc31BodyRoutes[pattern]; ok {
		return route
	}
	return brc31JSONRoute(maxBRC31DefaultBody)
}

// boundBRC31Body admits and buffers only requests the auth middleware will
// read: general BRC-31 messages and the handshake. Token-only requests pass
// through with their original body untouched.
func (s *Server) boundBRC31Body(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/auth" && r.Header.Get("X-BSV-Auth-Version") == "" {
			next.ServeHTTP(w, r)
			return
		}
		// AuthFetch reconstructs a signed request from its payload with a real
		// Body but ContentLength zero. Treat that representation as undeclared;
		// otherwise routeguard correctly assumes the body is empty and the auth
		// middleware verifies different bytes from the client.
		if r.ContentLength == 0 && r.Body != nil && r.Body != http.NoBody {
			r.ContentLength = -1
		}

		spec := brc31JSONRoute(maxBRC31DefaultBody)
		if mux != nil {
			spec = s.relayRouteBound(mux, r, brc31RouteFor(mux, r))
		} else if route, ok := brc31BodyRoutes[r.Pattern]; ok {
			spec = route
		}
		spec = s.channelBRC31BodyRoute(r, spec)
		spec = s.sidecarBRC31BodyRoute(r, spec)
		spec = headerPaidBEEFRoute(r, spec)
		innerLimit := spec.route.MaxBody
		// Recognition reads the route's table row only: storage, /relay/q
		// and the side-cars on the messagebox sub-mux, the other opted-in
		// routes on the paid chain.
		boundary := brc105WireBoundary(r)
		extended := spec.route
		var prefix []byte
		if boundary != "" && len(r.Header.Values(HeaderBSVPayment)) == 0 && s.takesFormPayment(r) {
			// Every opted-in route's form gets the SDK's form limit and the
			// parse weight, /broadcast included, whose own 32 MiB cap stays
			// for bodies that are not forms: 8 x 7 MiB + 32 MiB of parse
			// headroom fits an idle guard pool, declared or chunked.
			extended.MaxBody = maxBRC105MultipartBodyBytes
			extended.BEEFParse = true
			prefix = []byte("--" + boundary + "\r\n" + brc105PaymentPart)
		}
		contentLength := r.ContentLength
		declaredCap := extended.MaxBody
		if _, sidecarRequest := sidecarEntryOf(r); sidecarRequest && prefix != nil {
			// A side-car body that is not a payment form keeps the entry's
			// own max_body_bytes, as before side-cars took forms: the form cap
			// applies only once the payment prefix has matched, at the read
			// (ReadBodyWithPrefix below), still before any settlement.
			declaredCap = max(declaredCap, innerLimit)
		}
		if contentLength > declaredCap {
			s.refuseBRC31BodySize(w, r, declaredCap)
			return
		}

		guard := routeguard.Or(s.brc31BodyGuard)
		overInner := contentLength > innerLimit
		if overInner {
			// A declared oversize form gets the wire allowance only after a
			// bounded prefix match. All classification permits are returned
			// before waiting for the certificate.
			match, err := guard.MatchBodyPrefix(w, r, spec.route, prefix)
			if err != nil {
				routeguard.Refuse(w, r)
				s.writeBRC31RouteBodyError(w, r, err)
				return
			}
			if !match {
				s.refuseBRC31BodySize(w, r, innerLimit)
				return
			}
			spec.route = extended
		}
		if !s.waitForBRC31Certificate(w, r, prefix != nil) {
			return
		}
		if overInner {
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(prefix), r.Body), r.Body}
		}
		ticket, err := guard.Begin(w, r, spec.json)
		if err != nil {
			routeguard.Refuse(w, r)
			s.writeBRC31RouteBodyError(w, r, err)
			return
		}
		defer ticket.Close()

		original := r.Body
		var body []byte
		// Classify small declared forms here, after the certificate wait,
		// when the full matching prefix fits in the declared length.
		if !overInner && prefix != nil && (contentLength < 0 || contentLength >= int64(len(prefix))) {
			if contentLength >= 0 {
				extended.MaxBody = min(extended.MaxBody, innerLimit)
			}
			body, err = ticket.ReadBodyWithPrefix(w, r, spec.route, extended, prefix)
		} else {
			body, err = ticket.ReadBody(w, r, spec.route)
		}
		if original != nil {
			_ = original.Close()
		}
		if err != nil {
			s.writeBRC31RouteBodyError(w, r, err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		if boundary != "" {
			form := brc105MultipartRequest{boundary: boundary, wire: body, maxBody: innerLimit}
			r = r.WithContext(context.WithValue(r.Context(), brc105MultipartKey{}, form))
		}
		r = withBRC105BodyHash(r, body)
		done, ok := s.acceptBRC31Handshake(w, r, body)
		if !ok {
			return
		}
		defer done()
		proof, candidate := emptyMemberCertificateProof(r, body)
		if candidate {
			body = s.normalizeEmptyCertificateResponseForSDK(r, body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			observed := &brc31ResponseStatus{ResponseWriter: w}
			next.ServeHTTP(observed, r)
			if observed.successful() && s.brc31Sessions != nil {
				s.brc31Sessions.proveAllowedMember(proof.sessionNonce, proof.identity)
			}
			return
		}
		r = r.WithContext(routeguard.WithResponseTicket(r.Context(), ticket))
		next.ServeHTTP(w, r)
	})
}

type brc31ResponseStatus struct {
	http.ResponseWriter
	status int
}

func (w *brc31ResponseStatus) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *brc31ResponseStatus) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(body)
}

func (w *brc31ResponseStatus) successful() bool {
	return w.status >= http.StatusOK && w.status < http.StatusMultipleChoices
}

func (s *Server) refuseBRC31BodySize(w http.ResponseWriter, r *http.Request, limit int64) {
	routeguard.Refuse(w, r)
	if _, ok := sidecarEntryOf(r); ok {
		writeSidecarFailure(w, r, sidecar.BodyTooLarge())
		return
	}
	s.writeBRC31RouteBodyError(w, r, &http.MaxBytesError{Limit: limit})
}

func (s *Server) writeBRC31BodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	status := http.StatusBadRequest
	message := "invalid request body"
	switch {
	case errors.As(err, &tooLarge):
		status = http.StatusRequestEntityTooLarge
		message = "request body too large"
	case errors.Is(err, routeguard.ErrBusy):
		routeguard.SetRetryAfter(w)
		status = http.StatusServiceUnavailable
		message = "server busy"
	case errors.Is(err, routeguard.ErrReadTimeout):
		status = http.StatusRequestTimeout
		message = "request body timed out"
	}
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("BRC-31 request body refused", "status", status, "error_class", netguard.ErrorClass(err))
	writeError(w, status, message)
}

package api

import (
	"encoding/json"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/auth"
	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const (
	brc31CertificateWaitsPerClient = 4
	brc31CertificateWaitsGlobal    = 256
)

// brc31WaitAdmission is deliberately separate from routeguard: a request
// parked for certificate authentication holds only its request headers and a
// place in this pool. It has not read or reserved space for its body yet.
type brc31WaitAdmission struct {
	trustProxy bool
	trustHops  int

	mu        sync.Mutex
	changed   *sync.Cond
	total     int
	perClient map[string]int
}

func newBRC31WaitAdmission(trustProxy bool, trustHops int) *brc31WaitAdmission {
	if trustHops < 1 {
		trustHops = 1
	}
	a := &brc31WaitAdmission{
		trustProxy: trustProxy,
		trustHops:  trustHops,
		perClient:  make(map[string]int),
	}
	a.changed = sync.NewCond(&a.mu)
	return a
}

// acquire takes admission without waiting. The returned release function is
// valid only when ok is true.
func (a *brc31WaitAdmission) acquire(r *http.Request) (release func(), ok bool) {
	key := a.sourceKey(r)
	perClient := brc31CertificateWaitsPerClient * requestLimitFactor(r)
	a.mu.Lock()
	if a.total >= brc31CertificateWaitsGlobal || a.perClient[key] >= perClient {
		a.mu.Unlock()
		return nil, false
	}
	a.total++
	a.perClient[key]++
	a.changed.Broadcast()
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.total--
		if a.perClient[key]--; a.perClient[key] == 0 {
			delete(a.perClient, key)
		}
		a.changed.Broadcast()
		a.mu.Unlock()
	}, true
}

func (a *brc31WaitAdmission) sourceKey(r *http.Request) string {
	return rateLimitKey(clientIP(r, a.trustProxy, a.trustHops))
}

func (a *brc31WaitAdmission) sessionSourceKey(r *http.Request) (string, bool) {
	return routeguard.ClientKey(r, a.trustProxy, a.trustHops)
}

func (a *brc31WaitAdmission) waitUntilInUse(count int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.total < count {
		a.changed.Wait()
	}
}

func (a *brc31WaitAdmission) inUse() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.total
}

// waitForBRC31Certificate runs before routeguard sees or reads a general
// request's body. It refuses a request whose identity is not the one stored
// in the session it names, as the canonical client library does before it
// checks a signature, and parks a request on a certificate-pending session
// until that session changes. true means the ordinary guarded middleware path
// should continue.
func (s *Server) waitForBRC31Certificate(w http.ResponseWriter, r *http.Request, storageCandidate bool) bool {
	if s.brc31Sessions == nil || isBRC31Handshake(r) {
		return true
	}
	// Without the auth version the middleware takes its unauthenticated path,
	// and with another version the SDK refuses the message before it looks at
	// a session; either way the session is not touched.
	if r.Header.Get(brc104.HeaderVersion) != auth.AUTH_VERSION {
		return true
	}
	lookup := s.brc31Sessions.sessionForWait(r.Header.Get(brc104.HeaderYourNonce))
	if lookup.state == brc31SessionMissing {
		return true
	}
	// The middleware's own parse: a missing or malformed identity header gets
	// its more specific answer.
	identity, err := ec.PublicKeyFromString(r.Header.Get(brc104.HeaderIdentityKey))
	if err != nil {
		return true
	}
	if !sameBRC31Identity(identity, lookup.identity) {
		writeBRC31AuthenticationFailed(w, r)
		return false
	}
	if isMemberGASPRoute(r.URL.Path) && s.brc31Sessions.isProvenMember(r.Header.Get(brc104.HeaderYourNonce), identity.ToDERHex()) {
		return true
	}
	if lookup.state == brc31SessionAuthenticated {
		return true
	}
	release, admitted := s.brc31Waits.acquire(r)
	if !admitted {
		switch s.brc31Sessions.stateFor(&lookup) {
		case brc31SessionPending:
			if storageCandidate {
				routeguard.SetRetryAfter(w)
			}
			writeBRC31AuthCapacity(w, r)
			return false
		case brc31SessionRemoved:
			writeBRC31SessionNotFound(w, r)
			return false
		}
		return true
	}
	defer release()

	timer := time.NewTimer(s.brc31WaitTimeout)
	defer timer.Stop()
	for {
		select {
		case <-lookup.changed:
			if r.Context().Err() != nil {
				return false
			}
			// A removed session, including one replaced by a new session under
			// the same nonce, is answered here as the middleware answers a
			// session it cannot find, so the request never reaches the
			// middleware's own certificate wait with its body read. A session
			// that returned to pending is waited on again, on its new signal,
			// within the same timeout.
			switch s.brc31Sessions.stateFor(&lookup) {
			case brc31SessionAuthenticated:
				return true
			case brc31SessionRemoved:
				writeBRC31SessionNotFound(w, r)
				return false
			case brc31SessionPending:
				continue
			default:
				writeBRC31CertificateTimeout(w, r)
				return false
			}
		case <-r.Context().Done():
			return false
		case <-timer.C:
			if r.Context().Err() != nil {
				return false
			}
			// Prefer an authentication or removal signal that raced the timer,
			// and compare the exact entry so a same-nonce replacement is a
			// removal.
			switch s.brc31Sessions.stateFor(&lookup) {
			case brc31SessionAuthenticated:
				return true
			case brc31SessionRemoved:
				writeBRC31SessionNotFound(w, r)
				return false
			}
			writeBRC31CertificateTimeout(w, r)
			return false
		}
	}
}

func writeBRC31AuthCapacity(w http.ResponseWriter, r *http.Request) {
	writeBRC31AuthError(w, r, http.StatusServiceUnavailable, "ERR_AUTH_CAPACITY", "Authentication is temporarily at capacity", false)
}

func writeBRC31CertificateTimeout(w http.ResponseWriter, r *http.Request) {
	writeBRC31AuthError(w, r, http.StatusRequestTimeout, "CERTIFICATE_TIMEOUT", "Certificate request timed out", true)
}

func writeBRC31AuthenticationFailed(w http.ResponseWriter, r *http.Request) {
	writeBRC31AuthError(w, r, http.StatusUnauthorized, "ERR_AUTH_FAILED", "Authentication failed", false)
}

func writeBRC31SessionNotFound(w http.ResponseWriter, r *http.Request) {
	writeBRC31AuthError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Session not found", true)
}

type brc31ErrorBody struct {
	Status      string `json:"status"`
	Code        string `json:"code"`
	Description string `json:"description,omitempty"`
	Message     string `json:"message,omitempty"`
}

func writeBRC31AuthError(w http.ResponseWriter, r *http.Request, status int, code, message string, messageKey bool) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Accept"))
	body := []byte(message)
	if mediaType == "text/plain" {
		w.Header().Set("Content-Type", "text/plain")
	} else {
		w.Header().Set("Content-Type", "application/json")
		response := brc31ErrorBody{Status: "error", Code: code}
		if messageKey {
			response.Message = message
		} else {
			response.Description = message
		}
		body, _ = json.Marshal(response)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

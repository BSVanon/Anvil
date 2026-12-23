package sidecar

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const HeaderBodySHA256 = HeaderPrefix + "Body-SHA256"

// These headers select the representation, overlay inputs or SSE reconnect
// position. Every other header (including credentials) is discarded.
var scopedHeaders = [...]string{"Content-Type", "Last-Event-Id", "X-Includes-Off-Chain-Values", "X-Topics"}

// SignScopedRequest uses the v1 request fields with a scoped domain tag,
// followed by one name=quoted-value line per allowlisted header, in the order
// above. Values have HTTP optional whitespace trimmed, missing and empty values
// are equivalent, and duplicate fields are rejected. Send the hex BodySHA256 in
// HeaderBodySHA256 so the MAC can be checked before reading the body. The
// listener then checks the received bytes against that authenticated digest.
// Event-feed requests keep using SignRequest and its original v1 form.
func SignScopedRequest(secret string, fields RequestFields, headers http.Header) string {
	_, lines, ok := canonicalScopedHeaders(headers)
	if !ok {
		return ""
	}
	digest := scopedMAC(secret, fields, lines)
	if digest == nil {
		return ""
	}
	return "v2=" + hex.EncodeToString(digest)
}

func scopedMAC(secret string, fields RequestFields, lines []string) []byte {
	return requestMACWithHeaders(secret, fields, "anvil-sidecar-scoped-request/v2", lines)
}

func canonicalScopedHeaders(headers http.Header) (http.Header, []string, bool) {
	allowed := make(http.Header, len(scopedHeaders))
	lines := make([]string, 0, len(scopedHeaders))
	for _, name := range scopedHeaders {
		values := headers.Values(name)
		if len(values) > 1 {
			return nil, nil, false
		}
		value := strings.Trim(headers.Get(name), " \t")
		if value != "" {
			allowed.Set(name, value)
		}
		lines = append(lines, strings.ToLower(name)+"="+strconv.Quote(value))
	}
	return allowed, lines, true
}

func (c *Control) admitScoped(r *http.Request, scope string, now time.Time) (ScopedGrant, http.Header, [sha256.Size]byte, int) {
	fields, ok := controlRequestFields(r)
	if !ok || scope == "" || !namePattern.MatchString(fields.Name) ||
		fields.Timestamp < now.Add(-DefaultMaxSkew).Unix() || fields.Timestamp > now.Add(DefaultMaxSkew).Unix() {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}
	bodyHash := requestHeader(r, HeaderBodySHA256)
	signature := requestHeader(r, HeaderSignature)
	if len(bodyHash) != sha256.Size*2 || len(signature) != 3+sha256.Size*2 || !strings.HasPrefix(signature, "v2=") {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}
	_, hashErr := hex.Decode(fields.BodySHA256[:], []byte(bodyHash))
	digest, sigErr := hex.DecodeString(signature[3:])
	headers, lines, ok := canonicalScopedHeaders(r.Header)
	if hashErr != nil || sigErr != nil || !ok {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}
	c.registry.mu.RLock()
	defer c.registry.mu.RUnlock()
	svc := c.registry.services[fields.Name]
	if svc == nil || svc.blocked {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}
	secret, found := c.registry.secrets.snapshotSecret(svc.entry)
	if !found || !slices.Contains(svc.entry.Scopes, scope) ||
		!hmac.Equal(scopedMAC(secret, fields, lines), digest) {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}

	grant := ScopedGrant{registry: c.registry, svc: svc, scope: scope, secret: secret}
	// Reserve IDs only for rate-admitted requests. Hold the lock across both
	// checks and the reservation so parallel requests cannot reuse the ID.
	c.mu.Lock()
	defer c.mu.Unlock()
	cache := c.requestReplayCache(fields.Name)
	if !cache.available(fields.RequestID, now) {
		return ScopedGrant{}, nil, fields.BodySHA256, http.StatusUnauthorized
	}
	if !c.allowScopedLocked(fields.Name, now, svc.entry.controlRate(), svc.entry.controlBurst()) {
		return grant, nil, fields.BodySHA256, http.StatusTooManyRequests
	}
	cache.record(fields.RequestID, now, time.Unix(fields.Timestamp, 0))
	return grant, headers, fields.BodySHA256, 0
}

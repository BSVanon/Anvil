package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
)

type brc105BodyHashKey struct{}

const brc105StorageRecoveryVersion = "storage-v1:"

func withBRC105BodyHash(r *http.Request, body []byte) *http.Request {
	if r.Header.Get(HeaderBSVPayment) == "" {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), brc105BodyHashKey{}, sha256.Sum256(body)))
}

// A recovered payment serves the original request. For authenticated routes
// the body digest comes from the bytes already bounded by the BRC-31 guard.
func brc105RecoveryBinding(r *http.Request) string {
	contentType := r.Header.Get("Content-Type")
	if isBRC105StorageRequest(r) {
		return brc105StorageRecoveryVersion + brc105RecoveryBindingForType(r, brc105AuthenticatedContentType(contentType))
	}
	return brc105RecoveryBindingForType(r, contentType)
}

func brc105RecoveryBindingForType(r *http.Request, contentType string) string {
	if scope := sidecarRequestOf(r).binding; scope != "" {
		return scope
	}
	body, ok := r.Context().Value(brc105BodyHashKey{}).([sha256.Size]byte)
	if !ok {
		body = sha256.Sum256(nil)
	}
	h := sha256.New()
	for _, part := range []string{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, contentType, string(body[:])} {
		writePaymentBindingPart(h, part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (rec brc105RecoveryRecord) matchesRequest(r *http.Request) bool {
	// Legacy pending records already supported an immediate retry. After
	// insertion, an unbound record cannot establish the original request.
	if rec.Request == "" {
		return !rec.Inserted && sidecarRequestOf(r).binding == ""
	}
	if isBRC105StorageRequest(r) && !rec.hasStorageBinding() {
		return rec.Request == brc105RecoveryBindingForType(r, r.Header.Get("Content-Type"))
	}
	return rec.Request == brc105RecoveryBinding(r)
}

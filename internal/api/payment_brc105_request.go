package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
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
	if row, ok := brc105MultipartRow(r); ok && row.recovery == recoveryMultipartV1 && hasBRC105MultipartPayment(r) {
		return brc105MultipartRecoveryVersion + brc105RecoveryBindingForType(r, brc105NeutralContentType(contentType))
	}
	return brc105RecoveryBindingForType(r, contentType)
}

// brc105NeutralContentType is the type a multipart-v1 binding hashes: the
// authenticated media type, with application/octet-stream read as no type.
// SDK 4.1.1 labels an untyped body part application/octet-stream, while its
// header transport sends no Content-Type for the same call (a BRC-118 §4.3
// divergence), so the two transports agree only when both read as none.
func brc105NeutralContentType(contentType string) string {
	mediaType := brc105AuthenticatedContentType(contentType)
	if strings.EqualFold(mediaType, "application/octet-stream") {
		return ""
	}
	return mediaType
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
	if !isBRC105StorageRequest(r) {
		// Either transport may retry the other's record: a multipart record
		// names the neutral type, a header record the type as sent, which is
		// the authenticated type for an SDK call (none for an untyped body).
		contentType := r.Header.Get("Content-Type")
		_, opted := brc105MultipartRow(r)
		if hash, versioned := strings.CutPrefix(rec.Request, brc105MultipartRecoveryVersion); versioned {
			return opted && hash == brc105RecoveryBindingForType(r, brc105NeutralContentType(contentType))
		}
		if rec.Request == brc105RecoveryBindingForType(r, contentType) {
			return true
		}
		// A multipart retry whose part carries the SDK's default label
		// recovers a header record of the same call, typed or untyped.
		return opted && hasBRC105MultipartPayment(r) && brc105NeutralContentType(contentType) == "" &&
			(rec.Request == brc105RecoveryBindingForType(r, "") ||
				rec.Request == brc105RecoveryBindingForType(r, "application/octet-stream"))
	}
	return rec.Request == brc105RecoveryBinding(r)
}

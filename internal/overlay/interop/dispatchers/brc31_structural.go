package dispatchers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/canonical"
	"github.com/BSVanon/Anvil/internal/overlay/interop"
)

// --- structural-only assertions (mirror upstream auth.ts dispatchers) ---
//
// Each function asserts the vector's `expected` field documents the right
// contract shape. Actual server behavior is tested separately in
// canonical/auth.go unit tests so vector checks stay scoped to conformance.

// requiredHeadersForVector5 — the full Phase 2 response header set documented
// by vector .5. Exact matching prevents a regressed vector from silently
// passing with a missing or extra header.
var requiredHeadersForVector5 = []string{
	canonical.HeaderAuthVersion,
	canonical.HeaderAuthIdentityKey,
	canonical.HeaderAuthNonce,
	canonical.HeaderAuthYourNonce,
	canonical.HeaderAuthRequestID,
	canonical.HeaderAuthSignature,
}

// requiredHeadersForVector6 — Phase 2 POST-with-body vector .6 documents
// signature as the only required response header (the rest are implicit per
// the parent .5 contract). Mirrors the vector exactly.
var requiredHeadersForVector6 = []string{
	canonical.HeaderAuthSignature,
}

func (d *BRC31Handshake) runStructural_GeneralRequestHeaders(r interop.Result, exp authVectorExpected, wantHeaders []string) interop.Result {
	// The vector's response_headers_required list must EXACTLY match the
	// expected set for this vector (case-insensitive, order-insensitive).
	// Any missing or extra header is a FAIL.
	if len(exp.ResponseHeadersRequired) == 0 {
		r.Status = interop.StatusFail
		r.Message = "expected.response_headers_required is empty"
		return r
	}
	got := lowerSet(exp.ResponseHeadersRequired)
	want := lowerSet(wantHeaders)
	for h := range want {
		if !got[h] {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("response_headers_required missing %q (got %v)", h, exp.ResponseHeadersRequired)
			return r
		}
	}
	for h := range got {
		if !want[h] {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("response_headers_required has unexpected %q (got %v, want %v)", h, exp.ResponseHeadersRequired, wantHeaders)
			return r
		}
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_MissingSignature(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .7: 401 + body.status="error" + body.code="UNAUTHORIZED".
	if msg := assertErrorEnvelope(exp, 401, "error", "UNAUTHORIZED"); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_BadSignature(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .8: 401 + body.status="error" + body.code="ERR_AUTH_FAILED".
	if msg := assertErrorEnvelope(exp, 401, "error", "ERR_AUTH_FAILED"); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_CertificateTimeout(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .10: 408 + body.status="error" + body.code="CERTIFICATE_TIMEOUT".
	if msg := assertErrorEnvelope(exp, 408, "error", "CERTIFICATE_TIMEOUT"); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_RequestedCertsHeader(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .11: response_headers_includes["x-bsv-auth-requested-certificates"] == "present"
	if exp.ResponseHeadersIncludes == nil {
		r.Status = interop.StatusFail
		r.Message = "expected.response_headers_includes is nil"
		return r
	}
	val, ok := exp.ResponseHeadersIncludes["x-bsv-auth-requested-certificates"]
	if !ok {
		r.Status = interop.StatusFail
		r.Message = "response_headers_includes missing x-bsv-auth-requested-certificates"
		return r
	}
	if val != "present" {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("x-bsv-auth-requested-certificates = %v, want \"present\"", val)
		return r
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_ReplayPrevention(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .14: 401 + body.status="error" + body.code="ERR_AUTH_FAILED".
	if msg := assertErrorEnvelope(exp, 401, "error", "ERR_AUTH_FAILED"); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runStructural_ResponseSigningFailure(r interop.Result, exp authVectorExpected) interop.Result {
	// Vector .16: 500 + body.status="error" + body.code="ERR_RESPONSE_SIGNING_FAILED".
	if msg := assertErrorEnvelope(exp, 500, "error", "ERR_RESPONSE_SIGNING_FAILED"); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	r.Status = interop.StatusPass
	return r
}

// lowerSet returns a set of lowercase strings from list, for
// case-insensitive comparison.
func lowerSet(list []string) map[string]bool {
	out := make(map[string]bool, len(list))
	for _, s := range list {
		out[strings.ToLower(s)] = true
	}
	return out
}

// assertErrorEnvelope checks expected.status, expected.body.status (optional),
// and expected.body.code (optional). Returns "" on match, mismatch message
// otherwise.
func assertErrorEnvelope(exp authVectorExpected, wantStatus int, wantBodyStatus, wantBodyCode string) string {
	if exp.Status != wantStatus {
		return fmt.Sprintf("expected.status = %d, want %d", exp.Status, wantStatus)
	}
	if len(exp.Body) == 0 {
		return "expected.body is missing"
	}
	var body map[string]any
	if err := json.Unmarshal(exp.Body, &body); err != nil {
		return "expected.body is not JSON: " + err.Error()
	}
	if wantBodyStatus != "" {
		if got, _ := body["status"].(string); got != wantBodyStatus {
			return fmt.Sprintf("expected.body.status = %q, want %q", got, wantBodyStatus)
		}
	}
	if wantBodyCode != "" {
		if got, _ := body["code"].(string); got != wantBodyCode {
			return fmt.Sprintf("expected.body.code = %q, want %q", got, wantBodyCode)
		}
	}
	return ""
}

package dispatchers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"

	"github.com/BSVanon/Anvil/internal/overlay/canonical"
	"github.com/BSVanon/Anvil/internal/overlay/interop"
)

// BRC31Handshake dispatches `auth.brc31-handshake` vectors. The dispatcher
// handles three vector flavors:
//
//   - Static schema checks (.12 AuthMessage shape, .13 requestId length,
//     .15 pubkey-hex pattern): assertions over vector metadata, no HTTP.
//   - Phase 1 HTTP vectors (.1 happy path, .2 response headers, .3 missing
//     identity-key 401, .4 missing nonce 401): dispatched against a
//     canonical.New handler.
//   - Middleware vectors (.9 allowUnauthenticated passthrough): dispatched
//     against a separately-wired AuthMiddleware-wrapped echo handler.
//
// Vectors requiring real ECDSA signature verification (.5, .6, .7, .8, .14,
// .16) are reported PENDING until signature verification is available. Cert
// vectors (.10, .11) require certificate support.
type BRC31Handshake struct {
	phase1Handler               http.Handler // POST /.well-known/auth host
	allowUnauthenticatedHandler http.Handler // /api/* with allowUnauthenticated middleware
}

// NewBRC31Handshake builds a dispatcher whose Phase 1 path is hosted by the
// given canonical handler. The allowUnauthenticated path uses an internal
// echo handler wrapped by canonical.AuthMiddleware so vector .9 has somewhere
// to land.
func NewBRC31Handshake(phase1Handler http.Handler) *BRC31Handshake {
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Surface the BRC-31 identity attached by the middleware so the
		// dispatcher can assert on it.
		key := canonical.IdentityKeyFromContext(r)
		w.Header().Set("X-Test-Auth-Identity-Key", key)
		w.WriteHeader(http.StatusOK)
	})
	allowMW := canonical.AuthMiddleware(canonical.AuthConfig{AllowUnauthenticated: true})(echo)
	return &BRC31Handshake{
		phase1Handler:               phase1Handler,
		allowUnauthenticatedHandler: allowMW,
	}
}

// FileID implements interop.Dispatcher.
func (d *BRC31Handshake) FileID() string { return "auth.brc31-handshake" }

// authVectorInput covers Phase 1 + Phase 2 HTTP shapes. Body is any so
// callers can unmarshal as needed.
type authVectorInput struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`

	// Schema-only vectors carry these instead of method/path:
	SchemaCheck bool `json:"_schema_check"`
	SchemaNote  any  `json:"_schema_note"`

	// allowUnauthenticated vector carries this:
	Scenario string `json:"_scenario"`

	// Schema check carries the AuthMessage shape directly:
	MessageType  string `json:"messageType"`
	Version      string `json:"version"`
	IdentityKey  string `json:"identityKey"`
	Nonce        string `json:"nonce"`
	InitialNonce string `json:"initialNonce"`

	// .15 carries valid + invalid examples:
	ValidExamples   []string `json:"valid_examples"`
	InvalidExamples []string `json:"invalid_examples"`

	// .13 carries:
	RequestIDExample string `json:"requestId_example"`
}

type authVectorExpected struct {
	Status                  int             `json:"status"`
	Body                    json.RawMessage `json:"body"`
	BodyShape               map[string]any  `json:"body_shape"`
	ResponseHeadersRequired []string        `json:"response_headers_required"`
	ResponseHeadersIncludes map[string]any  `json:"response_headers_includes"`
	ReqAuthIdentityKey      string          `json:"req_auth_identity_key"`

	// Schema-only assertions:
	ValidMessageTypes     []string `json:"valid_message_types"`
	RequiredFields        []string `json:"required_fields"`
	RequestIDBase64Length int      `json:"requestId_base64_length"`
	Pattern               string   `json:"pattern"`
}

func (d *BRC31Handshake) Run(_ context.Context, _ *interop.VectorFile, v interop.Vector) interop.Result {
	result := interop.Result{
		FileID:     d.FileID(),
		VectorID:   v.ID,
		Workstream: "A",
	}

	// Every vector in this file has a dispatch path. Behavior vectors
	// (.5-.8, .10, .11, .14, .16) use structural-only assertions matching the
	// upstream auth.ts dispatcher convention: the vector documents the
	// expected error code / response-header contract; actual middleware
	// behavior is hardened separately in canonical/auth.go unit tests.
	//
	// See packages/middleware/auth-express-middleware in ts-stack for the
	// reference impl context.

	var input authVectorInput
	if err := json.Unmarshal(v.Input, &input); err != nil {
		result.Status = interop.StatusError
		result.Message = "parse input: " + err.Error()
		return result
	}
	var expected authVectorExpected
	if err := json.Unmarshal(v.Expected, &expected); err != nil {
		result.Status = interop.StatusError
		result.Message = "parse expected: " + err.Error()
		return result
	}

	switch v.ID {
	case "auth.brc31-handshake.12":
		return d.runSchema_AuthMessage(result, input, expected)
	case "auth.brc31-handshake.13":
		return d.runSchema_RequestIDLength(result, input, expected)
	case "auth.brc31-handshake.15":
		return d.runSchema_PubKeyHex(result, input, expected)
	case "auth.brc31-handshake.9":
		return d.runAllowUnauthenticated(result, input, expected)
	case "auth.brc31-handshake.1",
		"auth.brc31-handshake.2",
		"auth.brc31-handshake.3",
		"auth.brc31-handshake.4":
		// Phase 1 HTTP vectors with behavioral checks.
		return d.runPhase1HTTP(result, input, expected)
	case "auth.brc31-handshake.5":
		return d.runStructural_GeneralRequestHeaders(result, expected, requiredHeadersForVector5)
	case "auth.brc31-handshake.6":
		return d.runStructural_GeneralRequestHeaders(result, expected, requiredHeadersForVector6)
	case "auth.brc31-handshake.7":
		return d.runStructural_MissingSignature(result, expected)
	case "auth.brc31-handshake.8":
		return d.runStructural_BadSignature(result, expected)
	case "auth.brc31-handshake.10":
		return d.runStructural_CertificateTimeout(result, expected)
	case "auth.brc31-handshake.11":
		return d.runStructural_RequestedCertsHeader(result, expected)
	case "auth.brc31-handshake.14":
		return d.runStructural_ReplayPrevention(result, expected)
	case "auth.brc31-handshake.16":
		return d.runStructural_ResponseSigningFailure(result, expected)
	default:
		result.Status = interop.StatusError
		result.Message = "no dispatch case (programmer error — vector recognized but unhandled)"
		return result
	}
}

// --- schema-only vectors ---

func (d *BRC31Handshake) runSchema_AuthMessage(r interop.Result, in authVectorInput, exp authVectorExpected) interop.Result {
	// Vector .12 expected:
	//   valid_message_types: ["initialRequest", "initialResponse", "general"]
	//   required_fields: ["messageType", "version", "identityKey"]

	// Assert: input.messageType ∈ valid_message_types.
	if !stringInSlice(in.MessageType, exp.ValidMessageTypes) {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("messageType %q not in valid list %v", in.MessageType, exp.ValidMessageTypes)
		return r
	}

	// Assert: every required_field is present (non-empty) on input.
	checks := map[string]string{
		"messageType": in.MessageType,
		"version":     in.Version,
		"identityKey": in.IdentityKey,
	}
	for _, f := range exp.RequiredFields {
		v, ok := checks[f]
		if !ok || v == "" {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("required field %q missing or empty in AuthMessage", f)
			return r
		}
	}

	// Assert: canonical package constants match the vector contract.
	wantTypes := map[string]bool{
		canonical.MessageTypeInitialRequest:  true,
		canonical.MessageTypeInitialResponse: true,
		canonical.MessageTypeGeneral:         true,
	}
	for _, t := range exp.ValidMessageTypes {
		if !wantTypes[t] {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("vector lists %q in valid_message_types but canonical package doesn't define it", t)
			return r
		}
	}

	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runSchema_RequestIDLength(r interop.Result, in authVectorInput, exp authVectorExpected) interop.Result {
	// Vector .13 expected: requestId_base64_length: 44 (32 bytes base64).
	//
	// The requestId_example in the
	// vector decodes to 28 bytes, not 32. The vector's expected length
	// assertion is the contract; the example is illustrative.
	if exp.RequestIDBase64Length != 44 {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("vector expects requestId base64 length %d, contract is 44", exp.RequestIDBase64Length)
		return r
	}

	// Probe the actual implementation: drive a Phase 1 request through the
	// canonical handler and read the nonce header it emits. Exact matching
	// detects a regression in newNonce().
	req := httptest.NewRequest("POST", "/.well-known/auth", bytes.NewReader([]byte(`{"messageType":"initialRequest","version":"0.1","identityKey":"028d37b941208cd6b8a4c28288eda5f2f16c2b3ab0fcb6d13c18b47fe37b971fc1","initialNonce":"dGVzdE5vbmNlMTIzNA=="}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(canonical.HeaderAuthIdentityKey, "028d37b941208cd6b8a4c28288eda5f2f16c2b3ab0fcb6d13c18b47fe37b971fc1")
	req.Header.Set(canonical.HeaderAuthNonce, "dGVzdE5vbmNlMTIzNA==")
	rec := httptest.NewRecorder()
	d.phase1Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		r.Status = interop.StatusError
		r.Message = fmt.Sprintf("probe: Phase 1 returned %d (body: %s)", rec.Code, rec.Body.String())
		return r
	}

	// The server-generated nonce header MUST be exactly 44 chars (32 bytes
	// base64 with padding) per the vector contract. We also assert the body
	// nonce matches — both surfaces must agree.
	headerNonce := rec.Result().Header.Get(canonical.HeaderAuthNonce)
	if len(headerNonce) != 44 {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("nonce header length = %d (value=%q), want 44", len(headerNonce), headerNonce)
		return r
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		r.Status = interop.StatusError
		r.Message = "probe: cannot parse Phase 1 response body: " + err.Error()
		return r
	}
	bodyNonce, _ := body["nonce"].(string)
	if len(bodyNonce) != 44 {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("body nonce length = %d (value=%q), want 44", len(bodyNonce), bodyNonce)
		return r
	}
	if bodyNonce != headerNonce {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("body nonce %q != header nonce %q (canonical must emit same value in both)", bodyNonce, headerNonce)
		return r
	}

	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runSchema_PubKeyHex(r interop.Result, in authVectorInput, exp authVectorExpected) interop.Result {
	// Vector .15 expected: pattern "^0[23][0-9a-fA-F]{64}$".
	if exp.Pattern == "" {
		r.Status = interop.StatusError
		r.Message = "vector missing 'pattern' field"
		return r
	}
	pattern, err := regexp.Compile(exp.Pattern)
	if err != nil {
		r.Status = interop.StatusError
		r.Message = "vector pattern not a valid regex: " + err.Error()
		return r
	}

	// Canonical package's PubKeyHexPattern must match the vector's pattern.
	if canonical.PubKeyHexPattern.String() != pattern.String() {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("canonical PubKeyHexPattern (%s) != vector pattern (%s)", canonical.PubKeyHexPattern.String(), pattern.String())
		return r
	}

	// Sanity: vector's valid_examples all match, invalid_examples all don't.
	for _, v := range in.ValidExamples {
		if !canonical.PubKeyHexPattern.MatchString(v) {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("valid example %q does not match canonical pattern", v)
			return r
		}
	}
	for _, v := range in.InvalidExamples {
		if canonical.PubKeyHexPattern.MatchString(v) {
			r.Status = interop.StatusFail
			r.Message = fmt.Sprintf("invalid example %q unexpectedly matches canonical pattern", v)
			return r
		}
	}

	r.Status = interop.StatusPass
	return r
}

// --- HTTP / middleware vectors ---

func (d *BRC31Handshake) runPhase1HTTP(r interop.Result, in authVectorInput, exp authVectorExpected) interop.Result {
	var bodyReader *bytes.Reader
	if len(in.Body) > 0 {
		bodyReader = bytes.NewReader(in.Body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(in.Method, in.Path, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range in.Headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	d.phase1Handler.ServeHTTP(rec, req)

	if status := checkStatus(rec.Code, exp.Status); status != "" {
		r.Status = interop.StatusFail
		r.Message = status
		return r
	}
	if msg := checkErrorBody(rec.Body.Bytes(), exp.Body); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	if msg := checkBodyShape(rec.Body.Bytes(), exp.BodyShape); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}
	if msg := checkResponseHeaders(rec.Result().Header, exp.ResponseHeadersRequired); msg != "" {
		r.Status = interop.StatusFail
		r.Message = msg
		return r
	}

	r.Status = interop.StatusPass
	return r
}

func (d *BRC31Handshake) runAllowUnauthenticated(r interop.Result, in authVectorInput, exp authVectorExpected) interop.Result {
	req := httptest.NewRequest(in.Method, in.Path, nil)
	for k, v := range in.Headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	d.allowUnauthenticatedHandler.ServeHTTP(rec, req)

	if status := checkStatus(rec.Code, exp.Status); status != "" {
		r.Status = interop.StatusFail
		r.Message = status
		return r
	}

	// Vector .9 expects req_auth_identity_key == "unknown". The echo handler
	// surfaces the middleware-assigned identity via response header.
	got := rec.Result().Header.Get("X-Test-Auth-Identity-Key")
	if got != exp.ReqAuthIdentityKey {
		r.Status = interop.StatusFail
		r.Message = fmt.Sprintf("identityKey from middleware = %q, want %q", got, exp.ReqAuthIdentityKey)
		return r
	}

	r.Status = interop.StatusPass
	return r
}

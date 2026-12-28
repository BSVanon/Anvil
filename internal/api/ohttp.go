package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/ohttpgateway"
	ohttp "github.com/chris-wood/ohttp-go"
)

const (
	ohttpGatewayPath         = "/.well-known/ohttp-gateway"
	ohttpRequestType         = "message/ohttp-req"
	ohttpResponseType        = "message/ohttp-res"
	ohttpKeysType            = "application/ohttp-keys"
	ohttpRemoteAddr          = "192.0.2.1:0"
	defaultOHTTPDeadline     = 30 * time.Second
	maxOHTTPInnerHeaderBytes = 64 << 10
)

var (
	ohttpDecapsulated       = counters.Register(counters.Spec{Name: "ohttp_requests_decapsulated", Help: "OHTTP requests successfully decapsulated (operator only)"})
	ohttpRefusedContentType = counters.Register(counters.Spec{Name: "ohttp_refused_content_type", Help: "OHTTP outer requests refused for content type (operator only)"})
	ohttpRefusedTooLarge    = counters.Register(counters.Spec{Name: "ohttp_refused_request_too_large", Help: "OHTTP outer requests refused for size (operator only)"})
	ohttpRefusedRate        = counters.Register(counters.Spec{Name: "ohttp_refused_rate_limited", Help: "OHTTP outer requests refused by the gateway bucket (operator only)"})
	ohttpRefusedKey         = counters.Register(counters.Spec{Name: "ohttp_refused_key", Help: "OHTTP outer requests refused for an unknown key (operator only)"})
	ohttpRefusedDecrypt     = counters.Register(counters.Spec{Name: "ohttp_refused_decryption", Help: "OHTTP outer requests refused during decryption (operator only)"})
	ohttpRefusedBHTTP       = counters.Register(counters.Spec{Name: "ohttp_refused_binary_http", Help: "OHTTP inner requests refused as invalid Binary HTTP (operator only)"})
	ohttpRefusedTarget      = counters.Register(counters.Spec{Name: "ohttp_refused_target", Help: "OHTTP inner requests refused for their target (operator only)"})
	ohttpRefusedNested      = counters.Register(counters.Spec{Name: "ohttp_refused_nested", Help: "nested OHTTP inner requests refused (operator only)"})
	ohttpRefusedStream      = counters.Register(counters.Spec{Name: "ohttp_refused_stream", Help: "streaming OHTTP inner requests or responses refused (operator only)"})
	ohttpAnswersTooLarge    = counters.Register(counters.Spec{Name: "ohttp_answers_too_large", Help: "OHTTP inner answers refused for exceeding the response cap (operator only)"})
	ohttpRefusedDeadline    = counters.Register(counters.Spec{Name: "ohttp_refused_deadline", Help: "OHTTP inner requests refused after reaching the deadline (operator only)"})
	ohttpRefusedBusy        = counters.Register(counters.Spec{Name: "ohttp_refused_busy", Help: "OHTTP inner requests refused by the in-flight cap (operator only)"})
	ohttpInnerFailures      = counters.Register(counters.Spec{Name: "ohttp_inner_failures", Help: "OHTTP inner handlers that failed during dispatch (operator only)"})
	ohttpResponseFailures   = counters.Register(counters.Spec{Name: "ohttp_response_failures", Help: "OHTTP responses that could not be encoded or encrypted (operator only)"})
)

type ohttpSlot struct {
	p atomic.Pointer[ohttpgateway.Gateway]
}

// SetOHTTP installs the gateway. Nil leaves the public route mounted but off.
func (s *Server) SetOHTTP(gateway *ohttpgateway.Gateway, maxRequest, maxResponse, maxInFlight, sharedLimitFactor int) {
	s.ohttpMaxRequest = maxRequest
	s.ohttpMaxResponse = maxResponse
	if maxInFlight < 1 {
		maxInFlight = 1
	}
	if sharedLimitFactor < 1 {
		sharedLimitFactor = 1
	}
	s.ohttpInFlight = make(chan struct{}, maxInFlight)
	s.ohttpSharedFactor = sharedLimitFactor
	s.ohttp.p.Store(gateway)
}

func (s *Server) ohttpOrNil() *ohttpgateway.Gateway { return s.ohttp.p.Load() }

func (s *Server) registerOHTTPRoutes() {
	s.mux.HandleFunc("GET /.well-known/ohttp-gateway", cors(s.handleOHTTPConfig))
	post := s.handleOHTTPRequest
	if s.rateLimiter != nil {
		post = s.rateLimiter.Middleware(post)
	}
	s.mux.HandleFunc("POST /.well-known/ohttp-gateway", cors(post))
	s.mux.HandleFunc("OPTIONS /.well-known/ohttp-gateway", cors(func(http.ResponseWriter, *http.Request) {}))
}

func (s *Server) handleOHTTPConfig(w http.ResponseWriter, _ *http.Request) {
	gateway := s.ohttpOrNil()
	if gateway == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_OHTTP_DISABLED", "The OHTTP gateway is not enabled on this node.")
		return
	}
	w.Header().Set("Content-Type", ohttpKeysType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(gateway.Configs())
}

func (s *Server) handleOHTTPRequest(w http.ResponseWriter, outer *http.Request) {
	gateway := s.ohttpOrNil()
	if gateway == nil {
		writeCodedError(w, http.StatusNotFound, "ERR_OHTTP_DISABLED", "The OHTTP gateway is not enabled on this node.")
		return
	}
	mediaType, params, err := mime.ParseMediaType(outer.Header.Get("Content-Type"))
	if err != nil || mediaType != ohttpRequestType || len(params) != 0 {
		ohttpRefusedContentType.Inc()
		writeCodedError(w, http.StatusUnsupportedMediaType, "ERR_OHTTP_CONTENT_TYPE", "The request Content-Type must be message/ohttp-req.")
		return
	}
	limit := s.ohttpMaxRequest
	if limit <= 0 {
		limit = 1
	}
	if outer.ContentLength > int64(limit) {
		ohttpRefusedTooLarge.Inc()
		writeCodedError(w, http.StatusRequestEntityTooLarge, "ERR_OHTTP_REQUEST_TOO_LARGE", "The encapsulated request is too large.")
		return
	}
	ticket, raw, admitted := s.readOHTTPOuterBody(w, outer, limit)
	if !admitted {
		return
	}
	defer ticket.Close()
	if !gateway.Allow() {
		ohttpRefusedRate.Inc()
		w.Header().Set("Retry-After", "60")
		writeCodedError(w, http.StatusTooManyRequests, "ERR_OHTTP_RATE_LIMITED", "Too many OHTTP requests. Please retry later.")
		return
	}
	plain, responseContext, err := gateway.Decapsulate(raw)
	// The outer bytes are not needed once decrypted: release the body slot and
	// heap reservation before the inner request is built or dispatched, so an
	// inner route reading its own body through the same guard is not starved
	// by the outer request that carries it.
	ticket.Close()
	raw = nil
	if err != nil {
		if errors.Is(err, ohttpgateway.ErrUnknownKey) {
			ohttpRefusedKey.Inc()
			writeOHTTPUnknownKey(w)
		} else {
			ohttpRefusedDecrypt.Inc()
			writeCodedError(w, http.StatusBadRequest, "ERR_OHTTP_DECRYPT_FAILED", "The encapsulated request could not be decrypted.")
		}
		return
	}
	ohttpDecapsulated.Inc()
	inner, err := decodeOHTTPInnerRequest(plain)
	if err != nil {
		ohttpRefusedBHTTP.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST", "The inner Binary HTTP request is invalid.")
		return
	}
	if ohttpInnerHeaderBytes(inner.Header) > maxOHTTPInnerHeaderBytes {
		ohttpRefusedBHTTP.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_INVALID_REQUEST", "The inner Binary HTTP request is invalid.")
		return
	}
	if inner.URL.Path == ohttpGatewayPath {
		ohttpRefusedNested.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_TARGET_REFUSED", "The inner target is not allowed.")
		return
	}
	if !s.ohttpTargetAllowed(inner) {
		ohttpRefusedTarget.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_TARGET_REFUSED", "The inner target is not allowed.")
		return
	}
	if acceptsEventStream(inner.Header) {
		ohttpRefusedStream.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_STREAM_REFUSED", "Streaming is not available through OHTTP.")
		return
	}
	s.dispatchOHTTPInner(w, outer, inner, responseContext)
}

func (s *Server) dispatchOHTTPInner(w http.ResponseWriter, outer, inner *http.Request, responseContext *ohttpgateway.ResponseContext) {
	inFlight := s.ohttpInFlight
	select {
	case inFlight <- struct{}{}:
	default:
		ohttpRefusedBusy.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusServiceUnavailable, "ERR_OHTTP_BUSY", "The OHTTP gateway is busy. Please retry later.")
		return
	}
	stripOHTTPHeaders(inner.Header)
	inner.RemoteAddr = ohttpRemoteAddr
	inner.Host = inner.URL.Host
	inner.RequestURI = inner.URL.RequestURI()
	deadline := s.ohttpDeadline
	if deadline <= 0 {
		deadline = defaultOHTTPDeadline
	}
	ctx, cancel := context.WithTimeout(outer.Context(), deadline)
	defer cancel()
	inner = clientkey.WithSharedLimitFactor(clientkey.WithoutClientAddress(inner.WithContext(ctx)), s.ohttpSharedFactor)
	responseLimit := s.ohttpMaxResponse
	if responseLimit <= 0 {
		responseLimit = 1
	}
	recorder := newOHTTPResponseWriter(responseLimit)
	done := make(chan struct{})
	var failed atomic.Bool
	go func() {
		defer close(done)
		defer func() { <-inFlight }()
		defer func() {
			if recover() != nil {
				failed.Store(true)
				recorder.abandon()
				ohttpInnerFailures.Inc()
			}
		}()
		s.Handler().ServeHTTP(recorder, inner)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		recorder.abandon()
		ohttpRefusedDeadline.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusGatewayTimeout, "ERR_OHTTP_DEADLINE", "The inner request deadline was reached.")
		return
	}
	if failed.Load() {
		s.writeOHTTPInnerError(w, responseContext, http.StatusInternalServerError, "ERR_OHTTP_INNER_FAILED", "The inner request failed.")
		return
	}
	response := recorder.stop()
	if response.tooLarge {
		ohttpAnswersTooLarge.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadGateway, "ERR_OHTTP_RESPONSE_TOO_LARGE", "The inner response is too large.")
		return
	}
	if response.flushed || contentTypeIsEventStream(response.header.Get("Content-Type")) {
		ohttpRefusedStream.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadRequest, "ERR_OHTTP_STREAM_REFUSED", "Streaming is not available through OHTTP.")
		return
	}
	stripOHTTPHeaders(response.header)
	raw, err := marshalOHTTPResponse(response.status, response.header, response.body)
	if err != nil {
		ohttpResponseFailures.Inc()
		writeCodedError(w, http.StatusInternalServerError, "ERR_OHTTP_RESPONSE_FAILED", "The OHTTP response could not be created.")
		return
	}
	if len(raw) > responseLimit {
		ohttpAnswersTooLarge.Inc()
		s.writeOHTTPInnerError(w, responseContext, http.StatusBadGateway, "ERR_OHTTP_RESPONSE_TOO_LARGE", "The inner response is too large.")
		return
	}
	s.writeOHTTPEncodedResponse(w, responseContext, raw)
}

func (s *Server) writeOHTTPInnerError(w http.ResponseWriter, responseContext *ohttpgateway.ResponseContext, status int, code, description string) {
	body, _ := json.Marshal(codedError{Status: "error", Code: code, Description: description, Error: description})
	s.writeOHTTPResponse(w, responseContext, status, http.Header{"Content-Type": []string{"application/json"}}, append(body, '\n'))
}

func (s *Server) writeOHTTPResponse(w http.ResponseWriter, responseContext *ohttpgateway.ResponseContext, status int, header http.Header, body []byte) {
	raw, err := marshalOHTTPResponse(status, header, body)
	if err != nil {
		ohttpResponseFailures.Inc()
		writeCodedError(w, http.StatusInternalServerError, "ERR_OHTTP_RESPONSE_FAILED", "The OHTTP response could not be created.")
		return
	}
	s.writeOHTTPEncodedResponse(w, responseContext, raw)
}

func marshalOHTTPResponse(status int, header http.Header, body []byte) ([]byte, error) {
	encodedHeader := header.Clone()
	for name, values := range encodedHeader {
		if len(values) > 1 {
			encodedHeader[name] = []string{strings.Join(values, ", ")}
		}
	}
	response := &http.Response{StatusCode: status, Header: encodedHeader, Body: io.NopCloser(bytes.NewReader(body)), Trailer: nil}
	binaryResponse := ohttp.CreateBinaryResponse(response)
	return binaryResponse.Marshal()
}

// decodeOHTTPInnerRequest contains decoder failures from untrusted Binary HTTP.
func decodeOHTTPInnerRequest(raw []byte) (*http.Request, error) {
	return decodeOHTTPInnerRequestWith(raw, ohttp.UnmarshalBinaryRequest)
}

func decodeOHTTPInnerRequestWith(raw []byte, decode func([]byte) (*http.Request, error)) (request *http.Request, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			request = nil
			err = errors.New("invalid Binary HTTP request decoder panic")
		}
	}()
	request, err = decode(raw)
	if err != nil {
		return nil, err
	}
	if request == nil || len(request.Trailer) != 0 {
		return nil, errors.New("invalid Binary HTTP request trailers")
	}
	return request, nil
}

func ohttpInnerHeaderBytes(header http.Header) int {
	total := 0
	for name, values := range header {
		for _, value := range values {
			total += len(name) + len(value)
		}
	}
	return total
}

func writeOHTTPUnknownKey(w http.ResponseWriter) {
	body, _ := json.Marshal(map[string]any{
		"type":   "https://iana.org/assignments/http-problem-types#ohttp-key",
		"title":  "OHTTP key configuration unavailable",
		"status": http.StatusUnprocessableEntity,
		"detail": "The OHTTP key is not accepted. Fetch a fresh key configuration and retry.",
	})
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_, _ = w.Write(append(body, '\n'))
}

func (s *Server) writeOHTTPEncodedResponse(w http.ResponseWriter, responseContext *ohttpgateway.ResponseContext, raw []byte) {
	encapsulated, err := responseContext.Encapsulate(raw)
	if err != nil {
		ohttpResponseFailures.Inc()
		writeCodedError(w, http.StatusInternalServerError, "ERR_OHTTP_RESPONSE_FAILED", "The OHTTP response could not be created.")
		return
	}
	w.Header().Set("Content-Type", ohttpResponseType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encapsulated)
}

func (s *Server) ohttpTargetAllowed(inner *http.Request) bool {
	authority := inner.URL.Host
	if authority == "" {
		return true
	}
	public, err := url.Parse(s.publicURL)
	return err == nil && public.Host != "" && strings.EqualFold(authority, public.Host)
}

func acceptsEventStream(header http.Header) bool {
	for _, value := range header.Values("Accept") {
		for _, part := range strings.Split(value, ",") {
			if contentTypeIsEventStream(strings.TrimSpace(part)) {
				return true
			}
		}
	}
	return false
}

func contentTypeIsEventStream(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && strings.EqualFold(mediaType, "text/event-stream")
}

func stripOHTTPHeaders(header http.Header) {
	for _, token := range strings.Split(header.Get("Connection"), ",") {
		header.Del(strings.TrimSpace(token))
	}
	for name := range header {
		lower := strings.ToLower(name)
		if lower == "forwarded" || lower == "x-real-ip" || lower == "true-client-ip" || lower == "cf-connecting-ip" || lower == "x-client-ip" || strings.HasPrefix(lower, "x-forwarded-") {
			header.Del(name)
		}
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		header.Del(name)
	}
}

func init() {
	RegisterService(ServiceDef{
		Name: "ohttp_gateway", Key: "ohttp.enabled", Public: true,
		Summary: "RFC 9458 gateway for this node's own routes",
		On:      func(e *FeatureEnv) bool { return e.Srv.ohttpOrNil() != nil },
		Detail:  func(*FeatureEnv) map[string]any { return map[string]any{"key_config": ohttpGatewayPath} },
	})
}

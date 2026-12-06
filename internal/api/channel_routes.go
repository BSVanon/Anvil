package api

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

const maxChannelJSONBody int64 = 32 << 20
const maxChannelJSONOverhead = 512

type channelRouteState struct {
	mu          sync.RWMutex
	service     *channels.Service
	authHandler http.Handler
	mounted     bool
}

var channelRouteStates sync.Map

func (s *Server) channelRouteState() *channelRouteState {
	state, _ := channelRouteStates.LoadOrStore(s, &channelRouteState{})
	return state.(*channelRouteState)
}

// SetChannels installs the optional channel service after NewServer has built
// its shared BRC-31 middleware. It must be called before the server is used.
func (s *Server) SetChannels(service *channels.Service) {
	if service == nil {
		return
	}
	state := s.channelRouteState()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.service = service
	s.paymentGate.SetChannelPayments(service, s.channelTermsURL) // nil-safe; paid routes take updates (CH2-A)
	if state.mounted || state.authHandler == nil {
		return
	}
	s.mountChannelRoutesLocked(state)
}

// channelTermsURL is the terms URL a channel 402 names: the configured
// public URL, or else the request's own origin.
func (s *Server) channelTermsURL(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL + channelTermsPath
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + channelTermsPath
}

func (s *Server) channelService() *channels.Service {
	state := s.channelRouteState()
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.service
}

func (s *Server) channelBRC31BodyRoute(r *http.Request, spec brc31BodyRoute) brc31BodyRoute {
	if r.URL.Path != "/.well-known/bsv-channel/v1/fund" && r.URL.Path != "/.well-known/bsv-channel/v1/reissue" {
		return spec
	}
	service := s.channelService()
	if service == nil {
		return spec
	}
	maxEncoded := base64.StdEncoding.EncodedLen(service.MaxBEEFBytes())
	spec.route.MaxBody = int64(maxEncoded + maxChannelJSONOverhead)
	return spec
}

func (s *Server) mountChannelRoutesLocked(state *channelRouteState) {
	s.mux.HandleFunc("GET /.well-known/bsv-channel/v1/terms", s.openPublic(s.handleChannelTerms))
	s.mux.Handle("/.well-known/bsv-channel/v1/open", state.authHandler)
	s.mux.Handle("/.well-known/bsv-channel/v1/fund", state.authHandler)
	s.mux.Handle("/.well-known/bsv-channel/v1/reissue", state.authHandler)
	s.mux.Handle("/.well-known/bsv-channel/v1/close", state.authHandler)
	s.mux.Handle("/.well-known/bsv-channel/v1/status/", state.authHandler)
	state.mounted = true
}

func init() {
	brc31BodyRoutes["POST /.well-known/bsv-channel/v1/open"] = brc31JSONRoute(maxBRC31DefaultBody)
	brc31BodyRoutes["POST /.well-known/bsv-channel/v1/fund"] = brc31JSONRoute(maxChannelJSONBody)
	brc31BodyRoutes["POST /.well-known/bsv-channel/v1/reissue"] = brc31JSONRoute(maxChannelJSONBody)
	brc31BodyRoutes["GET /.well-known/bsv-channel/v1/status/{channelId}"] = brc31JSONRoute(maxBRC31DefaultBody)
}

type channelFundRequest struct {
	ChannelID   string `json:"channelId"`
	DepositBEEF string `json:"depositBeef"`
}

type channelReissueRequest struct {
	ChannelID   string `json:"channelId"`
	DepositBEEF string `json:"depositBeef"`
	DepositVout uint32 `json:"depositVout"`
}

func (s *Server) registerChannelPublicRoutes() {
	s.channelRouteState()
}

func (s *Server) registerChannelStatusRoute(sub *http.ServeMux) {
	// Keep the authenticated route inventory stable even when channels are
	// disabled. mountChannelStatusRoute controls whether it is externally
	// reachable, so the nil service cannot reach the handler.
	s.registerBRC31Route(sub, "POST /.well-known/bsv-channel/v1/open", http.HandlerFunc(s.handleChannelOpen))
	s.registerBRC31Route(sub, "POST /.well-known/bsv-channel/v1/fund", http.HandlerFunc(s.handleChannelFund))
	s.registerBRC31Route(sub, "POST /.well-known/bsv-channel/v1/reissue", http.HandlerFunc(s.handleChannelReissue))
	s.registerBRC31Route(sub, "GET /.well-known/bsv-channel/v1/status/{channelId}", http.HandlerFunc(s.handleChannelStatus))
	s.registerChannelCloseRoute(sub)
}

func (s *Server) mountChannelStatusRoute(wrapped http.Handler) {
	state := s.channelRouteState()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.authHandler = wrapped
	if state.service != nil && !state.mounted {
		s.mountChannelRoutesLocked(state)
	}
}

func (s *Server) handleChannelTerms(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.channelService().Terms())
}

func (s *Server) handleChannelOpen(w http.ResponseWriter, r *http.Request) {
	var request channels.OpenRequest
	if !decodeChannelJSON(w, r, &request, maxBRC31DefaultBody) {
		return
	}
	caller, ok := channelCaller(w, r)
	if !ok {
		return
	}
	if request.PayerIdentityKey != caller {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": channels.CodeUnknownChannel})
		return
	}
	response, err := s.channelService().Open(r.Context(), request)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelFund(w http.ResponseWriter, r *http.Request) {
	var request channelFundRequest
	service := s.channelService()
	maxEncoded := base64.StdEncoding.EncodedLen(service.MaxBEEFBytes())
	if !decodeChannelJSON(w, r, &request, int64(maxEncoded+maxChannelJSONOverhead)) {
		return
	}
	caller, ok := channelCaller(w, r)
	if !ok {
		return
	}
	if err := service.Authorize(request.ChannelID, caller); err != nil {
		s.writeChannelError(w, err)
		return
	}
	if len(request.DepositBEEF) > maxEncoded {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeTooLarge})
		return
	}
	beef, err := base64.StdEncoding.DecodeString(request.DepositBEEF)
	if err != nil || len(beef) == 0 {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeMalformed})
		return
	}
	response, err := service.Fund(r.Context(), request.ChannelID, caller, beef)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelReissue(w http.ResponseWriter, r *http.Request) {
	var request channelReissueRequest
	service := s.channelService()
	maxEncoded := base64.StdEncoding.EncodedLen(service.MaxBEEFBytes())
	if !decodeChannelJSON(w, r, &request, int64(maxEncoded+maxChannelJSONOverhead)) {
		return
	}
	caller, ok := channelCaller(w, r)
	if !ok {
		return
	}
	if err := service.Authorize(request.ChannelID, caller); err != nil {
		s.writeChannelError(w, err)
		return
	}
	if len(request.DepositBEEF) > maxEncoded {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeTooLarge})
		return
	}
	beef, err := base64.StdEncoding.DecodeString(request.DepositBEEF)
	if err != nil || len(beef) == 0 {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeMalformed})
		return
	}
	response, err := service.Reissue(r.Context(), request.ChannelID, caller, beef, request.DepositVout)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelStatus(w http.ResponseWriter, r *http.Request) {
	caller, ok := channelCaller(w, r)
	if !ok {
		return
	}
	status, err := s.channelService().StatusFor(r.Context(), r.PathValue("channelId"), caller)
	if err != nil {
		if channels.ErrorCode(err) == channels.CodeUnknownChannel {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": channels.CodeUnknownChannel})
			return
		}
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func channelCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return "", false
	}
	return hex.EncodeToString(identity.Compressed()), true
}

func decodeChannelJSON(w http.ResponseWriter, r *http.Request, target any, maxBody int64) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": channels.CodeMalformed})
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || int64(len(raw)) > maxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": channels.CodeTooLarge})
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": channels.CodeMalformed})
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": channels.CodeMalformed})
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": channels.CodeMalformed})
		return false
	}
	return true
}

func (s *Server) writeChannelError(w http.ResponseWriter, err error) {
	switch channels.ErrorCode(err) {
	case channels.CodeDoublePayment:
		writeChannelCode(w, http.StatusBadRequest, channels.CodeDoublePayment)
	case channels.CodeTermsViolation:
		writeChannelCode(w, http.StatusBadRequest, channels.CodeTermsViolation)
	case channels.CodeExists:
		writeChannelCode(w, http.StatusConflict, channels.CodeExists)
	case channels.CodeStale:
		writeChannelCode(w, http.StatusConflict, channels.CodeStale)
	case channels.CodeNothingToClose:
		writeChannelCode(w, http.StatusConflict, channels.CodeNothingToClose)
	case channels.CodeReissueRefused:
		writeChannelCode(w, http.StatusConflict, channels.CodeReissueRefused)
	case channels.CodeUnknownChannel:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeUnknownChannel)
	case channels.CodeNotCredited:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeNotCredited)
	case channels.CodeClosed:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeClosed)
	case channels.CodeExceedsDeposit:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeExceedsDeposit)
	case channels.CodeInsufficientPayment:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeInsufficientPayment)
	case channels.CodeBadSignature:
		writeChannelCode(w, http.StatusPaymentRequired, channels.CodeBadSignature)
	case channels.CodeTooMany:
		writeChannelCode(w, http.StatusTooManyRequests, channels.CodeTooMany)
	case channels.CodeTooLarge:
		writeChannelCode(w, http.StatusRequestEntityTooLarge, channels.CodeTooLarge)
	case channels.CodeUnavailable:
		writeChannelCode(w, http.StatusServiceUnavailable, channels.CodeUnavailable)
	default:
		writeChannelCode(w, http.StatusBadRequest, channels.CodeMalformed)
	}
}

func writeChannelCode(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

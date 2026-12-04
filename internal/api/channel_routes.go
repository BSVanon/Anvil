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

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
)

const maxChannelJSONBody int64 = 32 << 20

func init() {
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
	if s.channels == nil {
		return
	}
	s.mux.HandleFunc("GET /.well-known/bsv-channel/v1/terms", s.openPublic(s.handleChannelTerms))
	s.mux.HandleFunc("POST /.well-known/bsv-channel/v1/open", s.openPublic(s.handleChannelOpen))
	s.mux.HandleFunc("POST /.well-known/bsv-channel/v1/fund", s.openPublic(s.handleChannelFund))
	s.mux.HandleFunc("POST /.well-known/bsv-channel/v1/reissue", s.openPublic(s.handleChannelReissue))
}

func (s *Server) registerChannelStatusRoute(sub *http.ServeMux) {
	// Keep the authenticated route inventory stable even when channels are
	// disabled. mountChannelStatusRoute controls whether it is externally
	// reachable, so the nil service cannot reach the handler.
	s.registerBRC31Route(sub, "GET /.well-known/bsv-channel/v1/status/{channelId}", http.HandlerFunc(s.handleChannelStatus))
}

func (s *Server) mountChannelStatusRoute(wrapped http.Handler) {
	if s.channels != nil {
		s.mux.Handle("/.well-known/bsv-channel/v1/status/", wrapped)
	}
}

func (s *Server) handleChannelTerms(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.channels.Terms())
}

func (s *Server) handleChannelOpen(w http.ResponseWriter, r *http.Request) {
	var request channels.OpenRequest
	if !decodeChannelJSON(w, r, &request) {
		return
	}
	response, err := s.channels.Open(r.Context(), request)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelFund(w http.ResponseWriter, r *http.Request) {
	var request channelFundRequest
	if !decodeChannelJSON(w, r, &request) {
		return
	}
	beef, err := base64.StdEncoding.DecodeString(request.DepositBEEF)
	if err != nil || len(beef) == 0 {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeMalformed})
		return
	}
	response, err := s.channels.Fund(r.Context(), request.ChannelID, beef)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelReissue(w http.ResponseWriter, r *http.Request) {
	var request channelReissueRequest
	if !decodeChannelJSON(w, r, &request) {
		return
	}
	beef, err := base64.StdEncoding.DecodeString(request.DepositBEEF)
	if err != nil || len(beef) == 0 {
		s.writeChannelError(w, &channels.Error{Code: channels.CodeMalformed})
		return
	}
	response, err := s.channels.Reissue(r.Context(), request.ChannelID, beef, request.DepositVout)
	if err != nil {
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleChannelStatus(w http.ResponseWriter, r *http.Request) {
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil || identity == nil {
		writeCodedError(w, http.StatusUnauthorized, "ERR_BRC31_REQUIRED", "BRC-31 authentication is required.")
		return
	}
	status, err := s.channels.StatusFor(r.Context(), r.PathValue("channelId"), hex.EncodeToString(identity.Compressed()))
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

func decodeChannelJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": channels.CodeMalformed})
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxChannelJSONBody+1))
	if err != nil || int64(len(raw)) > maxChannelJSONBody || len(bytes.TrimSpace(raw)) == 0 {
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
	code := channels.ErrorCode(err)
	status := http.StatusInternalServerError
	switch code {
	case channels.CodeMalformed, channels.CodeDoublePayment, channels.CodeTermsViolation:
		status = http.StatusBadRequest
	case channels.CodeExists, channels.CodeStale, channels.CodeNothingToClose, channels.CodeReissueRefused:
		status = http.StatusConflict
	case channels.CodeUnknownChannel, channels.CodeNotCredited, channels.CodeClosed, channels.CodeExceedsDeposit,
		channels.CodeInsufficientPayment, channels.CodeBadSignature:
		status = http.StatusPaymentRequired
	default:
		code = channels.CodeMalformed
	}
	writeJSON(w, status, map[string]string{"error": code})
}

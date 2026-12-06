package api

import (
	"errors"
	"net/http"

	"github.com/BSVanon/Anvil/internal/channels"
)

// CH2-D: POST /.well-known/bsv-channel/v1/close (draft §7.2), behind the same
// BRC-31 handler as open, fund and reissue. The payer's answer is written
// after the node's own close path has run, so the txid in it is already out.

const channelClosePath = "/.well-known/bsv-channel/v1/close"

func init() {
	brc31BodyRoutes["POST "+channelClosePath] = brc31JSONRoute(maxBRC31DefaultBody)
}

type channelCloseRequest struct {
	ChannelID string `json:"channelId"`
	Seq       uint64 `json:"seq"`
	CloseSig  string `json:"closeSig"`
	ReturnSig string `json:"returnSig,omitempty"` // CH2-E: the payer's signature over the zero-amount split
}

type channelCloseResponse struct {
	ChannelID string `json:"channelId"`
	TxID      string `json:"txid"`
	State     string `json:"state"`
}

// channelStaleResponse is the stale refusal with the node's lastSeq (§7.2).
type channelStaleResponse struct {
	Error string `json:"error"`
	Seq   uint64 `json:"seq"`
}

func (s *Server) registerChannelCloseRoute(sub *http.ServeMux) {
	s.registerBRC31Route(sub, "POST "+channelClosePath, http.HandlerFunc(s.handleChannelClose))
}

func (s *Server) handleChannelClose(w http.ResponseWriter, r *http.Request) {
	var request channelCloseRequest
	if !decodeChannelJSON(w, r, &request, maxBRC31DefaultBody) {
		return
	}
	caller, ok := channelCaller(w, r)
	if !ok {
		return
	}
	record, err := s.channelService().CooperativeClose(r.Context(), channels.CloseRequest{
		ChannelID: request.ChannelID, Seq: request.Seq, CloseSig: request.CloseSig, ReturnSig: request.ReturnSig,
	}, caller)
	if err != nil {
		var staleErr *channels.StaleError
		if channels.ErrorCode(err) == channels.CodeStale && errors.As(err, &staleErr) {
			writeJSON(w, http.StatusConflict, channelStaleResponse{Error: channels.CodeStale, Seq: staleErr.Seq})
			return
		}
		s.writeChannelError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, channelCloseResponse{ChannelID: record.ChannelID, TxID: record.CloseTxID, State: record.State})
}

package api

import (
	"context"
	"net/http"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// EarningsWithdrawer is the operator-only wallet mutation used by the admin API.
type EarningsWithdrawer interface {
	Withdraw(context.Context, anvilwallet.WithdrawRequest) (*anvilwallet.WithdrawResult, error)
}

func (s *Server) handleAdminWalletWithdraw(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Address   string `json:"address"`
		PublicKey string `json:"public_key"`
	}
	if err := decodeAdminJSON(w, r, &request); err != nil {
		writeAdminDecodeError(w, err, "invalid withdrawal request")
		return
	}
	if s.earningsWithdrawer == nil {
		writeError(w, http.StatusServiceUnavailable, "wallet unavailable")
		return
	}
	result, err := s.earningsWithdrawer.Withdraw(r.Context(), anvilwallet.WithdrawRequest{
		Address: request.Address, PublicKey: request.PublicKey,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, "withdrawal could not be completed")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

package api

import "github.com/BSVanon/Anvil/internal/doctor"

// addWalletRepairFields adds the wallet repair's real backlog to the
// wallet.balance row while the node wallet's reconciler runs:
// repair_outstanding is the transactions repair still has to examine,
// repair_terminal the failed transactions it holds as terminal and skips.
// Without a reconciler the row is as before. The row carries them when the
// balance itself is unavailable too. It reports whether it added them.
func (s *Server) addWalletRepairFields(fields map[string]any) bool {
	if s.admin.cfg.WalletRepair == nil {
		return false
	}
	outstanding, terminal, enabled := s.admin.cfg.WalletRepair()
	if !enabled {
		return false
	}
	fields["repair_outstanding"] = outstanding
	fields["repair_terminal"] = terminal
	return true
}

// walletBalanceUnavailable is the wallet.balance row when the output walk
// failed or ran out of time: no balance, but the repair's figures, which do
// not depend on the walk.
func (s *Server) walletBalanceUnavailable() doctor.Result {
	row := doctor.Result{ID: "wallet.balance", Status: doctor.StatusWarn, Summary: "wallet balance is unavailable"}
	if repair := map[string]any{}; s.addWalletRepairFields(repair) {
		row.Fields = repair
	}
	return row
}

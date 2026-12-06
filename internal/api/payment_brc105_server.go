package api

// The server's handles on the BRC-105 recovery store, for the daemon's wiring
// (cmd/anvil/api_wire.go): the scan-tick retry, the operator health check and
// the operator's /stats block (handlers_status.go).

// RetryBRC105Payments runs one bounded pass over the BRC-105 payment records
// left by a stop or an unfinished insertion. The daemon registers it on the
// node wallet's scan loop, so each tick retries them.
func (s *Server) RetryBRC105Payments() {
	if s.paymentGate != nil {
		s.paymentGate.RetryBRC105Payments()
	}
}

// BRC105RecoveryWarning is the operator health check "brc105_recovery":
// empty when no record is left, otherwise how many are.
func (s *Server) BRC105RecoveryWarning() string {
	if s.paymentGate == nil {
		return ""
	}
	return s.paymentGate.brc105RecoveryWarning()
}

// brc105RecoveryStatus is the operator's /stats block, nil when the node
// takes no BRC-105 payment.
func (s *Server) brc105RecoveryStatus() map[string]interface{} {
	if s.paymentGate == nil {
		return nil
	}
	return s.paymentGate.brc105Status()
}

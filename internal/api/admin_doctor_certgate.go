package api

import "github.com/BSVanon/Anvil/internal/doctor"

// adminDoctorCertificatePaymentResults reports [certgate.payments]: how many
// paid paths are gated, whether the gate can admit anyone as its
// revocation_check needs (a spend watcher that can revoke, and in strict
// mode a revocation provider that answers), and the gate's admission
// counters. Its summary is always doctor.CertGatePaymentsSummary: the node
// is certificate-only for BRC-31. Nothing when the key is unset, so a node
// without it reports exactly as before.
func (s *Server) adminDoctorCertificatePaymentResults() []doctor.Result {
	policy := s.paymentCertificates
	if policy == nil {
		return nil
	}
	ready := policy.gate != nil && s.nodeWallet != nil
	fields := map[string]any{"paths": len(policy.listed)}
	if policy.gate != nil {
		readiness := policy.gate.Readiness()
		ready = ready && readiness.Ready()
		fields["spend_watcher"], fields["revocation_provider"] = readiness.SpendWatcher, readiness.Provider
	}
	fields["ready"] = ready
	for name, value := range s.certificateStats() {
		switch name {
		case "certgate_verified":
			fields["verified"] = value
		case "certgate_refused":
			fields["refused"] = value
		case "certgate_revoked":
			fields["revoked"] = value
		case "certgate_check_errors":
			fields["check_errors"] = value
		}
	}
	status := doctor.StatusOK
	if !ready {
		status = doctor.StatusFail
	}
	return []doctor.Result{{ID: doctor.CertGatePaymentsID, Status: status, Summary: doctor.CertGatePaymentsSummary, Fields: fields}}
}

package api

import "github.com/BSVanon/Anvil/internal/doctor"

// PaymentOffNoEarnings is why a node that sets a price takes no payment: it
// has no node wallet, or no store of the scripts it issues, so it could not
// put what it is paid into the earnings basket.
const PaymentOffNoEarnings = "the node wallet is unavailable, so priced routes take no payment"

// serverPaymentOff names why the configured node charges take no payment, or
// "" when they are taken (or none are configured).
func serverPaymentOff(cfg ServerConfig) string {
	if cfg.Earnings.PaymentOff != "" {
		return cfg.Earnings.PaymentOff
	}
	if configuredNodeCharges(cfg.PaymentSatoshis, cfg.EndpointPrices) &&
		(cfg.Wallet == nil || cfg.Earnings.PaymentScripts == nil) {
		return PaymentOffNoEarnings
	}
	return ""
}

// withoutUnrecordableNodeCharges removes the node's own prices from a server
// config that could not record what it earns, so a paid gate is never built
// without the issued-script store and the wallet that inserts earnings. App
// payments, which never pay the node, are left as configured.
func withoutUnrecordableNodeCharges(cfg ServerConfig) ServerConfig {
	if serverPaymentOff(cfg) == "" {
		return cfg
	}
	cfg.PaymentSatoshis, cfg.PayeeScriptHex, cfg.EndpointPrices = 0, "", nil
	return cfg
}

func configuredNodeCharges(price int, endpointPrices map[string]int) bool {
	if price > 0 {
		return true
	}
	for _, p := range endpointPrices {
		if p > 0 {
			return true
		}
	}
	return false
}

// paymentStatus is the operator's /stats view of payment: the BRC-121 state,
// or why the configured node charges take no payment at all.
func (s *Server) paymentStatus() map[string]interface{} {
	if s.paymentOff != "" {
		return map[string]interface{}{"offered": false, "reason": s.paymentOff}
	}
	return s.paymentGate.brc121Status()
}

// paymentOffDoctorResults reports, as a failed payment check, that configured
// node charges take no payment.
func (s *Server) paymentOffDoctorResults() []doctor.Result {
	return []doctor.Result{
		{ID: "brc121.offered", Status: doctor.StatusFail, Summary: s.paymentOff, Fields: map[string]any{"enabled": false}},
		{ID: "brc121.journal", Status: doctor.StatusSkipped, Code: doctor.CodeNotApplicable, Summary: "BRC-121 journal is not applicable"},
	}
}

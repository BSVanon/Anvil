package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// doctorCertificatePaymentChecks prints [certgate.payments]: the gated paths
// from the local configuration and the daemon's readiness and admission
// counts. A node without the key prints nothing, as before.
func doctorCertificatePaymentChecks(cfg *config.Config, apiAvailable bool) int {
	paths := cfg.CertGate.Payments.Paths
	if len(paths) == 0 {
		return 0
	}
	section("Certificate-Gated Paid Routes")
	pass("paid routes that require a certificate: %s", strings.Join(paths, ", "))
	if !apiAvailable {
		skip("certificate gate readiness: API not answering")
		return 0
	}
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		skip("certificate gate readiness: operator doctor report unavailable")
		return 0
	}
	structured, _ := response["results"].([]interface{})
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) == nil && result.ID == doctor.CertGatePaymentsID {
			return printCertificatePaymentResult(result)
		}
	}
	skip("certificate gate readiness: not reported (older node)")
	return 0
}

func printCertificatePaymentResult(result doctor.Result) int {
	counts := fmt.Sprintf("verified %v, refused %v, revoked %v, check errors %v",
		result.Fields["verified"], result.Fields["refused"], result.Fields["revoked"], result.Fields["check_errors"])
	switch result.Status {
	case doctor.StatusOK:
		pass("certificate gate is ready (%s)", counts)
	case doctor.StatusFail:
		fail("certificate gate is not ready: gated requests are refused — check [certgate], the node wallet, and the revocation spend watcher and provider")
		return 1
	default:
		skip("certificate gate readiness: not checked")
	}
	return 0
}

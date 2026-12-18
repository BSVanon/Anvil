package doctor

import (
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
)

// IPCertificateStatus applies the same expiry thresholds to both doctor views.
func IPCertificateStatus(cert gateway.IPCertStatus, now time.Time) Status {
	switch {
	case cert.NotAfter.IsZero(), !now.Before(cert.NotAfter), now.Before(cert.NotBefore):
		return StatusFail
	case cert.NotAfter.Sub(now) < 48*time.Hour, cert.LastError != "":
		return StatusWarn
	default:
		return StatusOK
	}
}

func collectGatewayIPChecks(inputs Inputs, now time.Time, put func(Result)) {
	collectGatewayAPIIPs(inputs, put)
	const id = "gateway.ip_cert"
	if !inputs.IPACMEEnabled {
		put(skippedResult(id, CodeNotApplicable))
		return
	}
	if !inputs.ACMETOSAccepted {
		put(Result{ID: id, Status: StatusFail, Fields: map[string]any{"acme_tos_accepted": false}})
	}
	for _, cert := range gateway.ReadIPCertStatus(inputs.DataDir, inputs.APIIPs) {
		fields := map[string]any{"ip": cert.IP, "present": !cert.NotAfter.IsZero()}
		if !cert.NotAfter.IsZero() {
			fields["not_after"] = cert.NotAfter.UTC().Format(time.RFC3339)
		}
		if code := RenewalErrorCode(cert.LastError); code != "" {
			fields["last_renewal_error"] = code
		}
		put(Result{ID: id, Status: IPCertificateStatus(cert, now), Fields: fields})
	}
}

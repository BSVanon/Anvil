package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestDoctorCertificatePaymentChecks(t *testing.T) {
	cfg := &config.Config{}
	if out := captureStdout(t, func() { doctorCertificatePaymentChecks(cfg, false) }); out != "" {
		t.Fatalf("paths empty printed %q", out)
	}
	cfg.CertGate.Payments.Paths = []string{"/status", "/broadcast"}
	out := captureStdout(t, func() { doctorCertificatePaymentChecks(cfg, false) })
	if !strings.Contains(out, "Certificate-Gated Paid Routes") || !strings.Contains(out, "/status, /broadcast") {
		t.Fatalf("gated paths not shown: %q", out)
	}
	ok := doctor.Result{ID: doctor.CertGatePaymentsID, Status: doctor.StatusOK,
		Fields: map[string]any{"verified": 3, "refused": 1, "revoked": 0, "check_errors": 2}}
	if out := captureStdout(t, func() { printCertificatePaymentResult(ok) }); !strings.Contains(out, "verified 3, refused 1, revoked 0, check errors 2") {
		t.Fatalf("counts not shown: %q", out)
	}
	var issues int
	out = captureStdout(t, func() {
		issues = printCertificatePaymentResult(doctor.Result{ID: doctor.CertGatePaymentsID, Status: doctor.StatusFail})
	})
	if issues != 1 || !strings.Contains(out, "not ready") {
		t.Fatalf("unready gate: issues=%d %q", issues, out)
	}
}

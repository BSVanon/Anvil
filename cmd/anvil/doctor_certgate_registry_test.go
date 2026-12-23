package main

import "github.com/BSVanon/Anvil/internal/doctor"

// The [certgate.payments] doctor printers' legacy output registrations, kept
// beside the shared registry (doctor_registry_test.go) and merged into it.
func init() {
	for key, registration := range buildLegacyDoctorRegistry(map[string][]legacyOutputRegistration{
		"doctorCertificatePaymentChecks": {
			r("pass", doctor.CertGatePaymentsID), r("skip", doctor.CertGatePaymentsID),
			r("skip", doctor.CertGatePaymentsID), r("skip", doctor.CertGatePaymentsID),
		},
		"printCertificatePaymentResult": {
			r("pass", doctor.CertGatePaymentsID), r("fail", doctor.CertGatePaymentsID), r("skip", doctor.CertGatePaymentsID),
		},
	}) {
		legacyDoctorRegistrations[key] = registration
	}
}

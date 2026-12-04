package config

import (
	"os"
	"strings"
	"testing"
)

func TestBRC105PaymentRecordingDocumentationMatchesFailureModes(t *testing.T) {
	raw, err := os.ReadFile("../../docs/PAYMENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	document := strings.Join(strings.Fields(string(raw)), " ")
	if strings.Contains(document, "ERR_PAYMENT_RECORDING` means the wallet accepted") {
		t.Fatal("ERR_PAYMENT_RECORDING documentation still claims that the wallet accepted")
	}
	for _, required := range []string{
		"claim could not be durably recorded before the wallet call",
		"wallet was not called and nothing was taken",
		"wallet refused the payment",
		"retry later",
		"never means that the wallet accepted",
	} {
		if !strings.Contains(document, required) {
			t.Errorf("ERR_PAYMENT_RECORDING documentation is missing %q", required)
		}
	}
}

package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// With the daemon unreachable, the offline report still carries the BRC-105
// recovery row as unavailable when payments and a wallet are configured, and
// leaves it out when payments are not (the row is not applicable then).
func TestOfflineDoctorReportsBRC105RecoveryUnavailable(t *testing.T) {
	cfg := &config.Config{}
	cfg.Node.DataDir = t.TempDir()
	saved := doctorReportAdminGet
	doctorReportAdminGet = func(string, string) map[string]interface{} { return nil }
	defer func() { doctorReportAdminGet = saved }()

	find := func(inputs doctor.Inputs) *doctor.Result {
		for _, r := range doctorReportRegisteredHealth(cfg, inputs) {
			if r.ID == "payments.brc105_recovery" {
				r := r
				return &r
			}
		}
		return nil
	}
	row := find(doctor.Inputs{WalletConfigured: true, PaymentsConfigured: true})
	if row == nil || row.Status != doctor.StatusWarn || row.Code != doctor.CodeUnavailable {
		t.Fatalf("offline brc105_recovery row = %+v, want a warn/unavailable row", row)
	}
	if row := find(doctor.Inputs{WalletConfigured: true}); row != nil {
		t.Fatalf("a node with no priced route got a brc105_recovery row: %+v", row)
	}
}

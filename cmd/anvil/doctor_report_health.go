package main

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

var doctorReportAdminGet = httpGetAuth

func doctorReportRegisteredHealth(cfg *config.Config, inputs doctor.Inputs) []doctor.Result {
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		return unavailableRegisteredHealth(inputs)
	}
	checks, _ := response["checks"].([]interface{})
	results := make([]doctor.Result, 0, len(checks))
	for _, raw := range checks {
		check, _ := raw.(map[string]interface{})
		name, _ := check["name"].(string)
		healthy, observed := check["healthy"].(bool)
		result, known := doctor.RegisteredHealthResult(name, healthy)
		if !known {
			continue
		}
		if !observed {
			result.Status = doctor.StatusWarn
			result.Code = doctor.CodeUnavailable
			result.Summary = "registered subsystem state is unavailable"
		}
		results = append(results, result)
	}
	return results
}

func unavailableRegisteredHealth(inputs doctor.Inputs) []doctor.Result {
	names := make([]string, 0, 4)
	if inputs.WalletConfigured {
		names = append(names, "wallet")
	}
	if inputs.MempoolConfigured {
		names = append(names, "mempool_monitor")
	}
	if inputs.NamedPeerCount > 0 {
		names = append(names, "overlay_member_sync", "overlay_member_peer")
	}
	results := make([]doctor.Result, 0, len(names))
	for _, name := range names {
		result, _ := doctor.RegisteredHealthResult(name, false)
		result.Code = doctor.CodeUnavailable
		result.Summary = "registered subsystem state is unavailable"
		results = append(results, result)
	}
	return results
}

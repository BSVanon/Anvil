package main

import (
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
)

func doctorMemberSyncWarnings(cfg *config.Config, apiURL string) {
	if cfg.API.AuthToken == "" {
		return
	}
	for _, warning := range memberSyncDoctorWarnings(httpGetAuth(apiURL+"/admin/doctor", cfg.API.AuthToken)) {
		warn("node warning: %s", warning)
	}
}

func doctorAvailableAPIExtras(cfg *config.Config, apiURL string) int {
	doctorMemberSyncWarnings(cfg, apiURL)
	if corsOK(apiURL + "/status") {
		pass("CORS headers present")
	} else {
		warn("no CORS headers on /status — Explorer won't work")
	}
	return doctorX402DiscoveryCheck(cfg, apiURL)
}

func doctorUnavailableAPIExtras() {
	skip("CORS headers: API not answering")
	skip("x402 discovery: API not answering")
}

func memberSyncDoctorWarnings(response map[string]interface{}) []string {
	checks, _ := response["checks"].([]interface{})
	warnings := make([]string, 0, 1)
	for _, raw := range checks {
		check, _ := raw.(map[string]interface{})
		name := check["name"]
		if (name != "overlay_member_sync" && name != "overlay_member_peer") || check["healthy"] == true {
			continue
		}
		if message, ok := check["message"].(string); ok && message != "" {
			warnings = append(warnings, fmt.Sprintf("%s: %s", check["name"], message))
		}
	}
	return warnings
}

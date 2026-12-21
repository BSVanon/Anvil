package main

import "fmt"

func doctorAvailableAPIExtras(apiURL string, response map[string]interface{}) {
	for _, warning := range memberSyncDoctorWarnings(response) {
		warn("node warning: %s", warning)
	}
	if corsOK(apiURL + "/status") {
		pass("CORS headers present")
	} else {
		warn("no CORS headers on /status — Explorer won't work")
	}
}

func doctorUnavailableAPIExtras(operatorUnavailable bool) {
	skip("CORS headers: API not answering")
	if operatorUnavailable {
		skip("x402 discovery: API not answering")
	}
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

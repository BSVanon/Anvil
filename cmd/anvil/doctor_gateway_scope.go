package main

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func doctorGatewayScopeTruncated(apiURL, token string, apiAvailable bool) {
	if !apiAvailable {
		skip("gateway scope truncation: API not answering")
		return
	}
	response := doctorReportAdminGet(apiURL+"/admin/doctor", token)
	if response == nil {
		skip("gateway scope truncation: operator doctor report unavailable")
		return
	}
	structured, _ := response["results"].([]interface{})
	found := false
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) != nil || result.ID != "gateway.scope_truncated" {
			continue
		}
		found = true
		switch result.Status {
		case doctor.StatusWarn:
			warn("gateway scope %v hit the %v limit (%v)", result.Fields["origin"], result.Fields["limit"], result.Fields["value"])
		case doctor.StatusOK:
			pass("gateway scopes are within their walk limits")
		default:
			skip("gateway scope truncation: not checked")
		}
	}
	if !found {
		skip("gateway scope truncation: not checked")
	}
}

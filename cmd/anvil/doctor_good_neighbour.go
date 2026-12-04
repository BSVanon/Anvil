package main

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// doctorGoodNeighbourChecks prints the Good neighbour section from the same
// structured results /admin/doctor returns, and counts failing findings.
func doctorGoodNeighbourChecks(cfg *config.Config, apiAvailable bool) int {
	if !apiAvailable {
		skip("good neighbour: API not answering")
		return 0
	}
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		skip("good neighbour: operator doctor report unavailable")
		return 0
	}
	structured, _ := response["results"].([]interface{})
	results := make([]doctor.Result, 0, len(structured))
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) == nil && result.Section == "good_neighbour" {
			results = append(results, result)
		}
	}
	return printGoodNeighbourResults(results)
}

func printGoodNeighbourResults(results []doctor.Result) int {
	issues := 0
	for _, result := range results {
		switch result.ID {
		case "good_neighbour.outbound":
			switch result.Status {
			case doctor.StatusFail:
				fail("outbound traffic: a duplicate advert, a tripped limit or a refusal alarm needs attention (duplicates %v, limit tripped %v, refusal alarm %v)",
					result.Fields["duplicates"], result.Fields["limit_tripped"], result.Fields["refusal_alert"])
				issues++
			case doctor.StatusWarn:
				warn("outbound traffic: a duplicate advert, a tripped limit or a refusal alarm needs attention (duplicates %v, limit tripped %v, refusal alarm %v)",
					result.Fields["duplicates"], result.Fields["limit_tripped"], result.Fields["refusal_alert"])
			case doctor.StatusOK:
				pass("outbound traffic is within the good neighbour limits")
			default:
				skip("outbound traffic: not checked")
			}
		case "good_neighbour.repeated_logs":
			if result.Status != doctor.StatusWarn && result.Status != doctor.StatusFail {
				continue
			}
			template, listed := result.Fields["template"].(string)
			if !listed {
				warn("repeated log lines were suppressed in the last hour")
			} else {
				warn("repeated log line (%v times in the last hour, some suppressed): %s", result.Fields["count"], template)
			}
		}
	}
	return issues
}

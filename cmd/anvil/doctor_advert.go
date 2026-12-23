package main

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
)

func doctorAdvertChecks(cfg *config.Config, apiAvailable bool) int {
	if !apiAvailable {
		skip("SHIP/SLAP adverts: API not answering")
		return printNodePostDoctor(offlineNodePostDoctor(cfg))
	}
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		skip("SHIP/SLAP adverts: operator doctor report unavailable")
		return printNodePostDoctor(offlineNodePostDoctor(cfg))
	}
	structured, _ := response["results"].([]interface{})
	results := make([]doctor.Result, 0, 1)
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) == nil && result.ID == "federation.advert_url" {
			results = append(results, result)
		}
	}
	return printAdvertResults(results) + printNodePostDoctor(doctorOperatorResults(response))
}

func printAdvertResults(results []doctor.Result) int {
	for _, result := range results {
		switch result.Status {
		case doctor.StatusWarn, doctor.StatusFail:
			message := "SHIP/SLAP advertisement mint failures are backing off"
			if result.Fields["paused_reason"] == doctor.AdvertJournalUnavailableReason {
				message = doctor.AdvertJournalUnavailableSummary
			} else if advertisable, _ := result.Fields["advertisable"].(bool); !advertisable {
				message = federation.HostingURLNotAdvertisableMessage
			} else if result.Status == doctor.StatusWarn {
				switch result.Fields["paused_reason"] {
				case doctor.AdvertFundingReason:
					message = doctor.AdvertFundingSummary
				case doctor.AdvertFundingUnconfirmedReason:
					message = doctor.AdvertFundingUnconfirmedSummary
				}
			}
			warn("%s (paused %v, failure streak %v, next allowed %v)", message,
				result.Fields["paused_reason"], result.Fields["failure_streak"], result.Fields["next_allowed"])
		case doctor.StatusOK:
			pass("SHIP/SLAP advertisement URL and mint gate are healthy")
		default:
			skip("SHIP/SLAP advertisement URL and mint gate: not checked")
		}
	}
	return 0
}

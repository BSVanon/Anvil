package main

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

// doctorChannelsChecks prints the Channels section from the same structured
// results /admin/doctor returns (CH2-F). Channel findings are warnings.
func doctorChannelsChecks(cfg *config.Config, apiAvailable bool) int {
	if !cfg.Channels.Enabled {
		skip("channels: off")
		return 0
	}
	if !apiAvailable {
		skip("channels: API not answering")
		return 0
	}
	endpoint := fmt.Sprintf("http://127.0.0.1%s/admin/doctor", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(endpoint, cfg.API.AuthToken)
	if response == nil {
		skip("channels: operator doctor report unavailable")
		return 0
	}
	structured, _ := response["results"].([]interface{})
	results := make([]doctor.Result, 0, 5)
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) == nil && result.Section == "channels" {
			results = append(results, result)
		}
	}
	printChannelsDoctorResults(results)
	return 0
}

func printChannelsDoctorResults(results []doctor.Result) {
	for _, result := range results {
		count := channelCount(result.Fields["count"])
		switch result.ID {
		case "channels.scheduler":
			switch result.Status {
			case doctor.StatusWarn:
				warn("channel close scheduler is not running; due closes wait")
			case doctor.StatusOK:
				pass("channel close scheduler is running")
			default:
				skip("channel close scheduler: not checked")
			}
		case "channels.overdue":
			switch result.Status {
			case doctor.StatusWarn:
				warn("%d channel(s) past the close height with no close broadcast", count)
			case doctor.StatusOK:
				pass("no channel close is overdue")
			default:
				skip("channel close deadlines: not checked")
			}
		case "channels.near_lock":
			switch result.Status {
			case doctor.StatusWarn:
				warn("%d channel close(s) unconfirmed with fewer than 6 blocks to the refund lock", count)
			case doctor.StatusOK:
				pass("no channel close is near its refund lock unconfirmed")
			default:
				skip("channel close confirmations: not checked")
			}
		case "channels.stale_tip":
			switch result.Status {
			case doctor.StatusWarn:
				warn("header tip is %d minute(s) old: paid channel updates are refused; closes still go out on an estimated height", channelCount(result.Fields["age_minutes"]))
			case doctor.StatusOK:
				pass("header tip is fresh enough for paid channel updates")
			default:
				skip("channel header freshness: not checked")
			}
		case "channels.terminal":
			if result.Status == doctor.StatusSkipped {
				skip("terminal channel records: not checked")
			} else {
				pass("%d closed channel record(s) kept until their retirement", count)
			}
		case "channels.write_uncertain":
			switch result.Status {
			case doctor.StatusWarn:
				warn("%d channel record(s) unavailable until restart (write uncertain)", count)
			case doctor.StatusOK:
				pass("every channel record is durable")
			default:
				skip("channel record durability: not checked")
			}
		case "channels.recheck":
			switch result.Status {
			case doctor.StatusWarn:
				warn("%d channel(s) await the header chain to recheck a kept proof; %d carry an accepted update and close at the due height", count, channelCount(result.Fields["with_update"]))
			case doctor.StatusOK:
				pass("no channel awaits a proof recheck")
			default:
				skip("channel proof rechecks: not checked")
			}
		case "channels.earnings_refused":
			switch result.Status {
			case doctor.StatusWarn:
				warn("%d closed channel(s) whose node output the earnings wallet refused; not retried", count)
			case doctor.StatusOK:
				pass("no channel close output was refused by the earnings wallet")
			default:
				skip("channel earnings refusals: not checked")
			}
		}
	}
}

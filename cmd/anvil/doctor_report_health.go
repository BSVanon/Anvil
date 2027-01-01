package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

var doctorReportAdminGet = httpGetAuth

func doctorReportRegisteredHealth(cfg *config.Config, inputs doctor.Inputs) []doctor.Result {
	apiURL := fmt.Sprintf("http://127.0.0.1%s", normalizePort(cfg.Node.APIListen))
	response := doctorReportAdminGet(apiURL+"/admin/doctor", cfg.API.AuthToken)
	if response == nil {
		results := append(unavailableRegisteredHealth(inputs), declaredReindexFallback(cfg), declaredQuotaFallback(cfg))
		results = append(results, offlineNodePostDoctor(cfg)...)
		count, state := doctorPublicMeshCount(apiURL)
		switch state {
		case meshCountWithheld:
			results = append(results, doctor.Result{ID: "mesh.live_peers", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable})
		case meshCountObserved:
			status := doctor.StatusOK
			if count == 0 && len(cfg.Mesh.Seeds) > 0 {
				status = doctor.StatusWarn
			}
			results = append(results, doctor.Result{ID: "mesh.live_peers", Status: status,
				Summary: "live mesh peer count is available", Fields: map[string]any{"count": int(count)}})
		}
		return append(results, cliDeclaredAdvertRetentionResults(cfg)...)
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
	observedReindex, observedQuota := false, false
	live := doctorOperatorResults(response)
	for _, result := range live {
		switch result.ID {
		case nodePostDoctorID, doctor.RestartScheduledID, doctor.PeerSilenceID, "overlay.declared_reindex", "overlay.declared_quota",
			"x402.discovery", "payment_paths.discovery", "payment_paths.arc_enabled", "mesh.live_peers",
			doctor.UHRPLegacyID, doctor.IndexCompletionPendingID, doctor.IndexCompletionAbandonedID, doctor.IdentityEvidenceID, doctor.IdentityIndexID:
			// The operator report supplies these live observations.
		default:
			if !strings.HasPrefix(result.ID, "good_neighbour.") && !strings.HasPrefix(result.ID, "storage.") {
				continue
			}
		}
		if result.ID == "overlay.declared_reindex" {
			observedReindex = true
		} else if result.ID == "overlay.declared_quota" {
			observedQuota = true
		}
		results = append(results, result)
	}
	if !observedReindex {
		results = append(results, declaredReindexFallback(cfg))
	}
	if !observedQuota {
		results = append(results, declaredQuotaFallback(cfg))
	}
	return append(results, declaredAdvertRetentionDoctorResults(cfg, live, true)...)
}

func doctorOperatorResults(response map[string]interface{}) []doctor.Result {
	var results []doctor.Result
	structured, _ := response["results"].([]interface{})
	for _, raw := range structured {
		encoded, err := json.Marshal(raw)
		if err != nil {
			continue
		}
		var result doctor.Result
		if json.Unmarshal(encoded, &result) != nil {
			continue
		}
		results = append(results, result)
	}
	return results
}

func declaredReindexFallback(cfg *config.Config) doctor.Result {
	state := operations.List(filepath.Join(cfg.Node.DataDir, "topics"), v3engine.ReservedTopicNames())
	if len(state.Loaded) == 0 {
		return doctor.Result{ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured}
	}
	return doctor.Result{ID: "overlay.declared_reindex", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable}
}

func declaredQuotaFallback(cfg *config.Config) doctor.Result {
	state := operations.List(filepath.Join(cfg.Node.DataDir, "topics"), v3engine.ReservedTopicNames())
	if len(state.Loaded) == 0 {
		return doctor.Result{ID: "overlay.declared_quota", Status: doctor.StatusSkipped, Code: doctor.CodeNotConfigured}
	}
	return doctor.Result{ID: "overlay.declared_quota", Status: doctor.StatusSkipped, Code: doctor.CodeUnavailable}
}

func unavailableRegisteredHealth(inputs doctor.Inputs) []doctor.Result {
	names := make([]string, 0, 4)
	if inputs.WalletConfigured {
		names = append(names, "wallet")
	}
	if inputs.WalletConfigured && inputs.PaymentsConfigured {
		// The daemon registers brc105_recovery with the node wallet; its
		// row is not applicable without a priced route.
		names = append(names, "brc105_recovery")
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

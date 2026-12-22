package main

import (
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func cliDeclaredAdvertRetentionResults(cfg *config.Config) []doctor.Result {
	if !cfg.Overlay.Enabled {
		return nil
	}
	dir := filepath.Join(cfg.Node.DataDir, "topics")
	return doctor.DeclaredAdvertRetentionResults(dir, operations.List(dir, v3engine.ReservedTopicNames()), false)
}

func declaredAdvertRetentionDoctorResults(cfg *config.Config, live []doctor.Result, apiObserved bool) []doctor.Result {
	if !cfg.Overlay.Enabled {
		return nil
	}
	if !apiObserved {
		return cliDeclaredAdvertRetentionResults(cfg)
	}
	var results []doctor.Result
	observed := false
	for _, result := range live {
		if result.ID == doctor.DeclaredAdvertRetentionID {
			observed = true
			if result.Status == doctor.StatusWarn {
				results = append(results, result)
			}
		}
	}
	if !observed {
		return cliDeclaredAdvertRetentionResults(cfg)
	}
	return results
}

func printDeclaredAdvertRetentionWarnings(results []doctor.Result) int {
	issues := 0
	for _, result := range results {
		// An uninitialized record accompanies a declaration refusal already
		// counted by doctorDeclaredTopicCheck.
		if result.Fields["refusal_code"] != operations.AdvertRetentionUninitialized {
			issues++
		}
		if topic, ok := result.Fields["topic"].(string); ok {
			warn("declared topic %s advertisements retained (%s)", topic, result.Fields["refusal_code"])
		} else {
			warn("advertisement withdrawal paused (%s)", result.Fields["refusal_code"])
		}
	}
	return issues
}

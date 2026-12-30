package main

import (
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migrationrun"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func doctorDeclaredTopicCheck(cfg *config.Config, useLiveRetention ...bool) int {
	topicsDir := filepath.Join(cfg.Node.DataDir, "topics")
	state := operations.List(topicsDir, v3engine.ReservedTopicNames())
	issues := 0
	if cfg.Overlay.Enabled && len(useLiveRetention) == 0 {
		issues += printDeclaredAdvertRetentionWarnings(doctor.DeclaredAdvertRetentionResults(topicsDir, state, false))
	}
	for _, item := range state.Loaded {
		pass("declared topic %s%s", item.Manager, topicDeclarationSuffix(item))
	}
	for _, refused := range state.Refused {
		fail("declared topic %s refused (%s): %s", refused.File, refused.Code, refused.Message)
		issues++
	}
	for _, refused := range migrationrun.ReadRefusals(cfg.Node.DataDir) {
		fail("declared topic %s refused (%s): %s", refused.File, refused.Code, refused.Message)
		issues++
	}
	if len(cfg.ARC.Broadcasters) == 0 {
		loaded, _ := declared.LoadDir(topicsDir, v3engine.ReservedTopicNames())
		for _, item := range loaded {
			if item.Decl.Admission.AdmitOn == "network_accepted" {
				warn("declared topic %s requires network acceptance but no broadcaster endpoint is configured — enable [arc] and configure a broadcaster", item.Decl.Manager)
				issues++
			}
		}
	}
	return issues
}

func doctorDeclaredTopicResult(item operations.Entry) doctor.Result {
	fields := map[string]any{"topic": item.Manager, "ship_advertisable": item.ShipAdvertisable}
	if item.Mode != "" {
		fields["mode"] = string(item.Mode)
	}
	return doctor.Result{ID: "config.declared_topic", Status: doctor.StatusOK, Summary: "declared topic is valid", Fields: fields}
}

func doctorDeclaredReindexSuggestions(overlayHealth map[string]interface{}) int {
	value := overlayHealth["declared_reindex_suggested"]
	count, _ := value.(float64)
	issues := max(0, int(count))
	if topics, ok := value.([]interface{}); ok {
		for _, topic := range topics {
			if _, ok := topic.(string); ok {
				issues++
			}
		}
	}
	if issues > 0 {
		warn("%d declared topic(s) need reindexing (%s)", issues, doctor.CodeDeclaredReindexRequired)
	}
	return issues
}

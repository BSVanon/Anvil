package main

import (
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migrationrun"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func doctorDeclaredTopicCheck(cfg *config.Config) int {
	issues := 0
	state := operations.List(filepath.Join(cfg.Node.DataDir, "topics"), v3engine.ReservedTopicNames())
	for _, refused := range state.Refused {
		fail("declared topic %s refused (%s): %s", refused.File, refused.Code, refused.Message)
		issues++
	}
	for _, refused := range migrationrun.ReadRefusals(cfg.Node.DataDir) {
		fail("declared topic %s refused (%s): %s", refused.File, refused.Code, refused.Message)
		issues++
	}
	return issues
}

func doctorDeclaredReindexSuggestions(overlayHealth map[string]interface{}) int {
	issues := 0
	if topics, ok := overlayHealth["declared_reindex_suggested"].([]interface{}); ok {
		for _, topic := range topics {
			if name, ok := topic.(string); ok {
				warn("declared topic %s needs reindexing — run: anvil topic reindex %s", name, name)
				issues++
			}
		}
	}
	return issues
}

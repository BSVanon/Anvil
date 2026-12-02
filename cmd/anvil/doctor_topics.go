package main

import (
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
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
	return issues
}

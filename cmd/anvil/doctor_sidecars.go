package main

import (
	"encoding/json"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func cliSidecarDiagnostics(cfg *config.Config) []sidecar.Diagnostic {
	if cfg.API.AuthToken != "" {
		value, err := sidecarAdminCall(cfg, "GET", "/admin/sidecars", nil)
		if err == nil {
			data, err := json.Marshal(value["sidecars"])
			var rows []sidecar.Diagnostic
			if err == nil && json.Unmarshal(data, &rows) == nil {
				return rows
			}
		}
	}
	return sidecar.OfflineDiagnostics(cfg.Node.DataDir)
}

func printSidecarDoctor(cfg *config.Config) int {
	rows := cliSidecarDiagnostics(cfg)
	if len(rows) == 0 {
		return 0
	}
	section("Side-cars")
	issues := 0
	for _, row := range rows {
		if row.Health == "healthy" && len(row.UnavailableBindings) == 0 {
			pass("sidecar.%s %s", row.Name, row.Health)
			continue
		}
		warn("sidecar.%s %s (last error %s, unavailable bindings %v)", row.Name, row.Health, row.LastError, row.UnavailableBindings)
		issues++
	}
	return issues
}

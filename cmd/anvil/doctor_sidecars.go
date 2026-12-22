package main

import (
	"encoding/json"
	"fmt"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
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

func cliSidecarStateCode(cfg *config.Config) string {
	if cfg.API.AuthToken != "" && sidecar.HasStateFootprint(cfg.Node.DataDir) {
		report, err := sidecarAdminCall(cfg, "GET", "/admin/doctor", nil)
		if err == nil {
			for _, result := range doctorOperatorResults(report) {
				if result.ID == doctor.SidecarStateID {
					code, _ := result.Fields["reason"].(string)
					return code
				}
			}
			return ""
		}
	}
	return sidecar.OfflineStateCode(cfg.Node.DataDir)
}

func printSidecarDoctor(cfg *config.Config) int {
	rows := cliSidecarDiagnostics(cfg)
	if code := cliSidecarStateCode(cfg); code != "" {
		rows = append(rows, sidecar.Diagnostic{Name: "state_file", OperatorHealth: sidecar.OperatorHealth{
			Health: "unreachable", LastError: code,
		}})
	}
	if len(rows) == 0 {
		return 0
	}
	section("Side-cars")
	issues := 0
	for _, row := range rows {
		if row.Health == "healthy" && len(row.UnavailableBindings) == 0 && len(row.DroppedHeaders) == 0 {
			pass("sidecar.%s %s", row.Name, row.Health)
			continue
		}
		dropped := ""
		if len(row.DroppedHeaders) != 0 {
			dropped = fmt.Sprintf(", dropped prohibited headers %v", row.DroppedHeaders)
		}
		warn("sidecar.%s %s (last error %s, unavailable bindings %v%s)", row.Name, row.Health, row.LastError, row.UnavailableBindings, dropped)
		issues++
	}
	return issues
}

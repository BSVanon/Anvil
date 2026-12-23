package main

import "github.com/BSVanon/Anvil/internal/doctor"

// printRestartScheduledDoctor says when the node will restart itself to apply
// saved settings. The row exists only while that restart is due, so a node
// without node.settings_restart_hour, or with nothing waiting, prints nothing.
func printRestartScheduledDoctor(results []doctor.Result) {
	for _, result := range results {
		if result.ID != doctor.RestartScheduledID || result.Status != doctor.StatusOK {
			continue
		}
		if due, ok := result.Fields["due_at"].(string); ok {
			pass("saved settings wait for a restart; the node restarts itself at %s (node.settings_restart_hour)", due)
		}
	}
}

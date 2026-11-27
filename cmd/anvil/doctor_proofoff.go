package main

import "github.com/BSVanon/Anvil/internal/config"

// doctorRemovedProofSchemeCheck prints doctor's own advisory line for each of
// the removed X402-Proof scheme's settings cfg still carries at a
// non-default value (config.RemovedProofSchemeSettingsAtNonDefault). An old
// anvil.toml that set one of them still loads and still runs; none of them
// does anything now, so this is advisory only and never counts toward
// doctor's issue total — the same treatment config.Load itself gives them.
func doctorRemovedProofSchemeCheck(cfg *config.Config) {
	for _, msg := range config.RemovedProofSchemeSettingsAtNonDefault(cfg) {
		warn("%s", msg)
	}
}

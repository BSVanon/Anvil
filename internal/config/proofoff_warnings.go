package config

import "log"

// removedProofSchemeReason explains, in every message
// RemovedProofSchemeSettingsAtNonDefault builds, why the setting named just
// before it does nothing now.
const removedProofSchemeReason = "this node removed the deprecated X402-Proof scheme, and the setting is ignored"

// RemovedProofSchemeSettingsAtNonDefault reports, as ready-to-print "x402: "
// messages, each of the deprecated X402-Proof scheme's five settings that
// cfg carries at a non-default value: an old anvil.toml that set any of them
// still loads, but none of them does anything now that the scheme is
// removed. Load itself no longer calls this, so callers choose how and
// whether to surface the messages: WarnRemovedProofSchemeSettings logs each
// one once, for the daemon-start path's own use; `anvil doctor` (cmd/anvil)
// prints its own advisory line for each instead, in its own style.
func RemovedProofSchemeSettingsAtNonDefault(cfg *Config) []string {
	var messages []string
	if cfg.API.X402ProofScheme {
		messages = append(messages, "x402: x402_proof_scheme is set to true; "+removedProofSchemeReason+
			"; requests using that header now get ERR_PROOF_PAYMENT_UNAVAILABLE instead of a challenge")
	}
	if cfg.API.X402MintBurst != 0 {
		messages = append(messages, "x402: x402_mint_burst is set; "+removedProofSchemeReason)
	}
	if cfg.API.X402MintsPerMinute != 0 {
		messages = append(messages, "x402: x402_mints_per_minute is set; "+removedProofSchemeReason)
	}
	if cfg.API.NoncePoolSize != 100 {
		messages = append(messages, "x402: nonce_pool_size is set; "+removedProofSchemeReason)
	}
	if cfg.API.RequireMempool {
		messages = append(messages, "x402: require_mempool is set to true; "+removedProofSchemeReason)
	}
	return messages
}

// WarnRemovedProofSchemeSettings logs each of
// RemovedProofSchemeSettingsAtNonDefault's messages once. Only the
// daemon-start path (cmd/anvil main) calls this, once, right after a
// successful Load — so `anvil token`, `anvil doctor` and the other CLI
// subcommands stay silent here.
func WarnRemovedProofSchemeSettings(cfg *Config) {
	for _, msg := range RemovedProofSchemeSettingsAtNonDefault(cfg) {
		log.Print(msg)
	}
}

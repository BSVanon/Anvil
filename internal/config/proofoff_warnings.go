package config

import "log"

// warnRemovedProofSchemeSettings warns once, at startup, for each of the
// deprecated X402-Proof scheme's five settings that cfg carries at a
// non-default value: an old anvil.toml that set any of them still loads, but
// none of them does anything now that the scheme is removed.
func warnRemovedProofSchemeSettings(cfg *Config) {
	const removed = "this node removed the deprecated X402-Proof scheme, and the setting is ignored"
	if cfg.API.X402ProofScheme {
		log.Printf("x402: x402_proof_scheme is set to true; %s; requests using that scheme now get the normal payment challenge", removed)
	}
	if cfg.API.X402MintBurst != 0 {
		log.Printf("x402: x402_mint_burst is set; %s", removed)
	}
	if cfg.API.X402MintsPerMinute != 0 {
		log.Printf("x402: x402_mints_per_minute is set; %s", removed)
	}
	if cfg.API.NoncePoolSize != 100 {
		log.Printf("x402: nonce_pool_size is set; %s", removed)
	}
	if cfg.API.RequireMempool {
		log.Printf("x402: require_mempool is set to true; %s", removed)
	}
}

package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

func TestDoctorRemovedProofSchemeCheckDefaultsSilent(t *testing.T) {
	cfg := config.Config{API: config.APIConfig{NoncePoolSize: 100}}
	out := captureStdout(t, func() {
		doctorRemovedProofSchemeCheck(&cfg)
	})
	if out != "" {
		t.Fatalf("got output %q, want none", out)
	}
}

func TestDoctorRemovedProofSchemeCheckWarnsEachNonDefault(t *testing.T) {
	cfg := config.Config{API: config.APIConfig{
		X402ProofScheme:    true,
		X402MintBurst:      7,
		X402MintsPerMinute: 3,
		NoncePoolSize:      5,
		RequireMempool:     true,
	}}
	out := captureStdout(t, func() {
		doctorRemovedProofSchemeCheck(&cfg)
	})
	for _, want := range []string{
		"x402_proof_scheme", "x402_mint_burst", "x402_mints_per_minute", "nonce_pool_size", "require_mempool",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing advisory for %s: %q", want, out)
		}
	}
	if n := strings.Count(out, "⚠"); n != 5 {
		t.Fatalf("got %d advisory lines, want 5: %q", n, out)
	}
}

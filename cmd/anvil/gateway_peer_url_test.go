package main

import "testing"

func TestGatewayPeerMeshURLFormsAreAcceptedWithoutRewrite(t *testing.T) {
	for _, raw := range []string{"wss://peer.example/mesh", "ws://peer.example:8333"} {
		got, err := validateGatewayPeerURL(raw, "ws", "wss")
		if err != nil {
			t.Errorf("validateGatewayPeerURL(%q): %v", raw, err)
			continue
		}
		if got != raw {
			t.Errorf("validateGatewayPeerURL(%q) = %q; configured URLs must not be rewritten", raw, got)
		}
	}
}

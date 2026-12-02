package main

import (
	"strings"
	"testing"
)

func TestMemberSyncDoctorWarningsIncludesOnlyOperatorPeerProbe(t *testing.T) {
	response := map[string]interface{}{"checks": []interface{}{
		map[string]interface{}{"name": "wallet", "healthy": false, "message": "unrelated"},
		map[string]interface{}{"name": "overlay_member_peer", "healthy": false, "message": "https://peer.invalid (ERR_GASP_MEMBER_FORBIDDEN)"},
	}}
	warnings := memberSyncDoctorWarnings(response)
	joined := strings.Join(warnings, "\n")
	if len(warnings) != 1 || !strings.Contains(joined, "https://peer.invalid") || !strings.Contains(joined, memberGASPForbiddenCode) {
		t.Fatalf("warnings = %q", warnings)
	}
}

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

func TestAdminDoctorScopeTruncationWarnsAndClears(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Doctor: doctor.Inputs{Configured: true, GatewayEnabled: true}}})
	truncated := []gateway.ScopeTruncation{{Origin: strings.Repeat("a", 64) + "_0", Limit: "outpoints", Value: 100}}
	srv.SetAdminScopeTruncations(func() []gateway.ScopeTruncation { return truncated })
	warned := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if warned.Code != http.StatusOK || !strings.Contains(warned.Body.String(), `"id":"gateway.scope_truncated","status":"warn"`) || !strings.Contains(warned.Body.String(), `"limit":"outpoints"`) {
		t.Fatalf("warn report = %d %s", warned.Code, warned.Body.String())
	}
	truncated = nil
	clean := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if clean.Code != http.StatusOK || !strings.Contains(clean.Body.String(), `"id":"gateway.scope_truncated","status":"ok"`) {
		t.Fatalf("clean report = %d %s", clean.Code, clean.Body.String())
	}
}

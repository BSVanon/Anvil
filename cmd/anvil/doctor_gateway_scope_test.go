package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestDoctorGatewayScopeTruncationPrint(t *testing.T) {
	previous := doctorReportAdminGet
	t.Cleanup(func() { doctorReportAdminGet = previous })
	origin := strings.Repeat("a", 64) + "_0"
	doctorReportAdminGet = func(string, string) map[string]interface{} {
		return scopeDoctorResponse(doctor.Result{Section: "gateway", ID: "gateway.scope_truncated", Status: doctor.StatusWarn, Fields: map[string]any{
			"origin": origin, "limit": "outpoints", "value": 100,
		}})
	}
	out := captureStdout(t, func() { doctorGatewayScopeTruncated("http://127.0.0.1", "token", true) })
	if !strings.Contains(out, origin) || !strings.Contains(out, "outpoints limit") {
		t.Fatalf("output = %q", out)
	}
}

func scopeDoctorResponse(results ...doctor.Result) map[string]interface{} {
	raw, _ := json.Marshal(map[string]any{"results": results})
	var response map[string]interface{}
	_ = json.Unmarshal(raw, &response)
	return response
}

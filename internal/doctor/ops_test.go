package doctor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestOpsRowsAreAbsentUntilObservedAndPassTheBoundary(t *testing.T) {
	report := Collect(context.Background(), Inputs{Configured: true, ConfigLoaded: true})
	for _, result := range report.Results {
		if strings.HasPrefix(result.ID, "ops.") {
			t.Fatalf("an unconfigured node reports %s", result.ID)
		}
	}
	report = Collect(context.Background(), Inputs{Configured: true, ConfigLoaded: true, LocalResults: []Result{
		{ID: OpsAlertWebhookID, Status: StatusWarn, Fields: map[string]any{"state": OpsStateFailing, "last_error": "timeout"}},
	}})
	got := map[string]Result{}
	for _, result := range report.Results {
		if strings.HasPrefix(result.ID, "ops.") {
			got[result.ID] = result
		}
	}
	if len(got) != 1 {
		t.Fatalf("ops rows = %+v", got)
	}
	webhook := got[OpsAlertWebhookID]
	if webhook.Status != StatusWarn || webhook.Fields["state"] != OpsStateFailing || webhook.Fields["last_error"] != "timeout" {
		t.Fatalf("webhook row = %+v", webhook)
	}
	if !HealthyResults([]Result{webhook}) {
		t.Fatal("a failing monitor must not make the node unhealthy")
	}
}

func TestOpsRowRefusesAnythingButTheClosedFields(t *testing.T) {
	for name, fields := range map[string]map[string]any{
		"a url as the error": {"state": OpsStateFailing, "last_error": "https://monitor.example/token"},
		"an unknown state":   {"state": "degraded"},
		"an extra field":     {"state": OpsStateOK, "url": "https://monitor.example/token"},
	} {
		result, ok := SanitizeResult(Result{ID: OpsAlertWebhookID, Status: StatusWarn, Fields: fields})
		if !ok {
			t.Fatalf("%s: rejected outright", name)
		}
		wire, _ := json.Marshal(result)
		if strings.Contains(string(wire), "monitor.example") || result.Code != CodeInvalidResult {
			t.Fatalf("%s: %s", name, wire)
		}
	}
}

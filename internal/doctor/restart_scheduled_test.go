package doctor

import (
	"context"
	"testing"
)

func restartScheduledRows(fields map[string]any) []Result {
	report := Collect(context.Background(), Inputs{LocalResults: []Result{{
		ID: RestartScheduledID, Status: StatusOK, Fields: fields,
	}}})
	var rows []Result
	for _, result := range report.Results {
		if result.ID == RestartScheduledID {
			rows = append(rows, result)
		}
	}
	return rows
}

func TestRestartScheduledRowIsOptional(t *testing.T) {
	for _, result := range Collect(context.Background(), Inputs{}).Results {
		if result.ID == RestartScheduledID {
			t.Fatalf("row present with no observation: %+v", result)
		}
	}
}

func TestRestartScheduledRowCarriesOnlyATimestamp(t *testing.T) {
	rows := restartScheduledRows(map[string]any{"due_at": "2026-12-23T03:00:00+00:00"})
	if len(rows) != 1 || rows[0].Status != StatusOK || rows[0].Fields["due_at"] != "2026-12-23T03:00:00Z" {
		t.Fatalf("rows = %+v", rows)
	}
	rows = restartScheduledRows(map[string]any{"due_at": "2026-12-23T03:00:00Z", "path": "/var/lib/anvil"})
	if len(rows) != 1 || rows[0].Code != CodeInvalidResult || len(rows[0].Fields) != 0 {
		t.Fatalf("a field outside the contract must void the row: %+v", rows)
	}
}

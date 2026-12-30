package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/stretchr/testify/require"
)

func TestReportJSONCarriesIndexCompletionPending(t *testing.T) {
	original := doctorReportAdminGet
	t.Cleanup(func() { doctorReportAdminGet = original })
	doctorReportAdminGet = func(string, string) map[string]interface{} {
		return map[string]interface{}{"results": []interface{}{
			map[string]interface{}{"id": "overlay.index_completion_pending", "status": "warn",
				"code": "index_completion_pending", "fields": map[string]interface{}{"count": 2.0}},
		}}
	}
	cfg := &config.Config{}
	cfg.Node.APIListen = "127.0.0.1:9333"
	report := doctor.Collect(t.Context(), doctor.Inputs{LocalResults: doctorReportRegisteredHealth(cfg, doctor.Inputs{})})
	for _, row := range report.Results {
		if row.ID == "overlay.index_completion_pending" {
			require.Equal(t, doctor.StatusWarn, row.Status)
			require.EqualValues(t, 2, row.Fields["count"])
			require.Equal(t, "index completion pending", row.Summary)
			return
		}
	}
	t.Fatal("report-json dropped overlay.index_completion_pending")
}

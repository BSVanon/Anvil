package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestPrintPeerSilenceDoctorCountsOnlyAWarnRow(t *testing.T) {
	warnRow := doctor.Result{ID: doctor.PeerSilenceID, Status: doctor.StatusWarn,
		Fields: map[string]any{"watched": 2.0, "silent": 1.0, "silent_peers": []any{opsSurfaceKeyA}}}
	okRow := doctor.Result{ID: doctor.PeerSilenceID, Status: doctor.StatusOK, Fields: map[string]any{"watched": 2.0, "silent": 0.0}}
	other := doctor.Result{ID: doctor.RestartScheduledID, Status: doctor.StatusWarn}
	for name, test := range map[string]struct {
		results []doctor.Result
		want    int
	}{
		"absent without a watch list": {nil, 0},
		"ok":                          {[]doctor.Result{okRow}, 0},
		"warn":                        {[]doctor.Result{other, warnRow}, 1},
	} {
		if got := printPeerSilenceDoctor(test.results); got != test.want {
			t.Fatalf("%s: issues = %d, want %d", name, got, test.want)
		}
	}
}

func TestReportJSONCarriesThePeerSilenceRowFromTheOperatorReport(t *testing.T) {
	original := doctorReportAdminGet
	doctorReportAdminGet = func(string, string) map[string]interface{} {
		return map[string]interface{}{"results": []interface{}{
			map[string]interface{}{"id": doctor.PeerSilenceID, "status": "warn", "fields": map[string]interface{}{
				"watched": 1.0, "silent": 1.0, "silent_peers": []interface{}{opsSurfaceKeyA},
			}},
		}}
	}
	t.Cleanup(func() { doctorReportAdminGet = original })
	cfg := &config.Config{}
	cfg.Node.APIListen = "127.0.0.1:9333"
	for _, result := range doctorReportRegisteredHealth(cfg, doctor.Inputs{}) {
		if result.ID == doctor.PeerSilenceID && result.Status == doctor.StatusWarn {
			return
		}
	}
	t.Fatal("the report-json path dropped the mesh.peer_silence row")
}

func TestPeerWatchWantedIgnoresThisNodesOwnKey(t *testing.T) {
	const self = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for name, test := range map[string]struct {
		list []string
		want bool
	}{
		"empty":         {nil, false},
		"only self":     {[]string{self}, false},
		"only self, up": {[]string{"02AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, false},
		"self + other":  {[]string{self, other}, true},
	} {
		if got := peerWatchWanted(config.OpsConfig{WatchPeers: test.list}, self); got != test.want {
			t.Fatalf("%s: wanted = %v, want %v", name, got, test.want)
		}
	}
}

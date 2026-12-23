package api

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
)

func TestAdminDoctorAdvertURLAndBackoff(t *testing.T) {
	next := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		state AdvertDoctorState
		want  doctor.Status
	}{
		{name: "invalid active URL", state: AdvertDoctorState{Advertising: true, PublicURL: "http://1.2.3.4:9333"}, want: doctor.StatusWarn},
		{name: "valid URL", state: AdvertDoctorState{Advertising: true, PublicURL: "https://h.example"}, want: doctor.StatusOK},
		{name: "inactive advertiser", state: AdvertDoctorState{PublicURL: "http://1.2.3.4:9333"}, want: doctor.StatusSkipped},
		{name: "failure streak", state: AdvertDoctorState{Advertising: true, PublicURL: "https://h.example", PausedReason: "backing off", FailureStreak: 3, NextAllowed: next}, want: doctor.StatusWarn},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{Admin: AdminConfig{FederationAdvert: func() AdvertDoctorState { return test.state }}})
			result := doctorResultByID(t, srv.adminDoctorAdvertResults(), "federation.advert_url")
			if result.Status != test.want {
				t.Fatalf("status = %s, want %s: %#v", result.Status, test.want, result)
			}
			if test.want == doctor.StatusSkipped {
				if result.Code != doctor.CodeNotApplicable || len(result.Fields) != 0 {
					t.Fatalf("inactive publication row: %#v", result)
				}
				return
			}
			if result.Fields["failure_streak"] != test.state.FailureStreak {
				t.Fatalf("failure_streak = %#v", result.Fields["failure_streak"])
			}
			if result.Fields["advertisable"] != (test.state.PublicURL == "https://h.example") {
				t.Fatalf("advertisable = %#v", result.Fields["advertisable"])
			}
			if test.state.FailureStreak == 3 {
				if result.Fields["paused_reason"] != "backing off" || result.Fields["next_allowed"] != next.Format(time.RFC3339) {
					t.Fatalf("gate fields = %#v", result.Fields)
				}
			}
			if test.name == "invalid active URL" && result.Summary != federation.HostingURLNotAdvertisableMessage {
				t.Fatalf("summary = %q", result.Summary)
			}
		})
	}
}

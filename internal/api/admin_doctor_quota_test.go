package api

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func TestAdminDoctorWarnsForEachDeclaredTopicOverQuota(t *testing.T) {
	registry := health.New()
	over := []health.TopicQuota{
		{Topic: "tm_zeta", Counted: true, Bytes: 20, QuotaBytes: 20},
		{Topic: "tm_alpha", Counted: true, Bytes: 30, QuotaBytes: 20},
		{Topic: "tm_beta", Counted: true, Bytes: 19, QuotaBytes: 20},
	}
	registry.SetDeclaredQuotaSource(func() []health.TopicQuota { return over })
	srv := NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}, {Manager: "tm_zeta"}}},
		TopicHealth: registry,
	}})
	results := srv.adminDoctorDeclaredQuotaResults()
	if len(results) != 2 {
		t.Fatalf("results=%#v", results)
	}
	for i, topic := range []string{"tm_alpha", "tm_zeta"} {
		if results[i].ID != "overlay.declared_quota" || results[i].Status != doctor.StatusWarn || results[i].Fields["topic"] != topic {
			t.Fatalf("result %d=%#v", i, results[i])
		}
	}
	over = over[2:]
	result := doctorResultByID(t, srv.adminDoctorDeclaredQuotaResults(), "overlay.declared_quota")
	if result.Status != doctor.StatusOK {
		t.Fatalf("under quota result=%#v", result)
	}
}

func TestAdminDoctorDeclaredQuotaSkipsWithoutTopicsOrSource(t *testing.T) {
	srv := NewServer(ServerConfig{Admin: AdminConfig{TopicHealth: health.New()}})
	result := doctorResultByID(t, srv.adminDoctorDeclaredQuotaResults(), "overlay.declared_quota")
	if result.Status != doctor.StatusSkipped || result.Code != doctor.CodeNotConfigured {
		t.Fatalf("no topic result=%#v", result)
	}
	srv = NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}}},
		TopicHealth: health.New(),
	}})
	result = doctorResultByID(t, srv.adminDoctorDeclaredQuotaResults(), "overlay.declared_quota")
	if result.Status != doctor.StatusSkipped || result.Code != doctor.CodeUnavailable {
		t.Fatalf("no source result=%#v", result)
	}
}

func TestAdminDoctorReportsUncountedDeclaredTopicAsUnavailable(t *testing.T) {
	registry := health.New()
	registry.SetDeclaredQuotaSource(func() []health.TopicQuota {
		return []health.TopicQuota{{Topic: "tm_alpha", Counted: false, QuotaBytes: 20}}
	})
	srv := NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}}},
		TopicHealth: registry,
	}})
	result := doctorResultByID(t, srv.adminDoctorDeclaredQuotaResults(), "overlay.declared_quota")
	if result.Status != doctor.StatusSkipped || result.Code != doctor.CodeUnavailable || result.Fields["topic"] != "tm_alpha" {
		t.Fatalf("uncounted topic result=%#v", result)
	}
}

func TestAdminTopicsShowsStoredSizeAndQuota(t *testing.T) {
	registry := health.New()
	registry.SetDeclaredQuotaSource(func() []health.TopicQuota {
		return []health.TopicQuota{{Topic: "tm_alpha", Counted: true, Outputs: 3, Bytes: 99, QuotaBytes: 1000}}
	})
	srv := NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}}},
		TopicHealth: registry,
	}})
	got := srv.adminTopics().Storage
	if len(got) != 1 || got[0].Outputs != 3 || got[0].Bytes != 99 || got[0].QuotaBytes != 1000 {
		t.Fatalf("storage=%+v", got)
	}
}

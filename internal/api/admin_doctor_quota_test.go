package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
)

func TestAdminDoctorWarnsWhenDeclaredTopicReachesQuotaThreshold(t *testing.T) {
	registry := health.New()
	quotas := []health.TopicQuota{
		{Topic: "tm_alpha", Counted: true, Bytes: 79, QuotaBytes: 100},
		{Topic: "tm_beta", Counted: true, Bytes: 80, QuotaBytes: 100, IndexQuotaRefusals: 2, StoredBytesRefusals: 3},
		{Topic: "tm_zeta", Counted: true, Bytes: 100, QuotaBytes: 100, IndexQuotaRefusals: 4, StoredBytesRefusals: 5},
	}
	registry.SetDeclaredQuotaSource(func() []health.TopicQuota { return quotas })
	srv := NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:             operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}, {Manager: "tm_beta"}, {Manager: "tm_zeta"}}},
		TopicHealth:           registry,
		TopicQuotaWarnPercent: 80,
	}})
	results := srv.adminDoctorDeclaredQuotaResults()
	if len(results) != 2 {
		t.Fatalf("results=%#v", results)
	}
	for i, want := range []struct {
		topic, summary string
		percent        int
	}{{"tm_beta", "topic tm_beta at 80% of its stored-bytes quota", 80}, {"tm_zeta", "at or over its stored-bytes quota", 100}} {
		if results[i].ID != "overlay.declared_quota" || results[i].Status != doctor.StatusWarn || results[i].Fields["topic"] != want.topic || results[i].Fields["used_percent"] != want.percent || !strings.Contains(results[i].Summary, want.summary) {
			t.Fatalf("result %d=%#v", i, results[i])
		}
		if results[i].Fields["index_quota_refusals"] != uint64(2+i*2) || results[i].Fields["stored_bytes_refusals"] != uint64(3+i*2) {
			t.Fatalf("result %d refusal counters=%#v", i, results[i].Fields)
		}
	}
	encoded, err := json.Marshal(srv.adminTopics().Storage)
	if err != nil || !strings.Contains(string(encoded), `"used_percent":80`) || !strings.Contains(string(encoded), `"stored_bytes_refusals":3`) {
		t.Fatalf("admin topic storage=%s err=%v", encoded, err)
	}
	quotas = quotas[:1]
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

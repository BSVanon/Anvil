package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

type siteConfigDoctorSource struct {
	stubSiteScopeReporter
	diagnostics []gateway.SiteConfigDiagnostic
}

func (s *siteConfigDoctorSource) SiteConfigDiagnostics() []gateway.SiteConfigDiagnostic {
	return s.diagnostics
}

func TestAdminDoctorSiteConfigBoundary(t *testing.T) {
	srv := rootDoctorServer(nil)
	source := &siteConfigDoctorSource{}
	srv.SetGatewayScopeReporter(source)
	for _, rows := range [][]gateway.SiteConfigDiagnostic{
		nil,
		{{Host: "site.example", SiteConfigIssue: gateway.SiteConfigIssue{Code: "header_invalid", Count: 2}}},
		{{SiteConfigIssue: gateway.SiteConfigIssue{Code: "inventory_reset", Count: 1}}},
	} {
		source.diagnostics = rows
		response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
		var report struct {
			Results []struct {
				ID, Status string
				Fields     map[string]any
			}
		}
		if err := json.Unmarshal(response.Body.Bytes(), &report); response.Code != http.StatusOK || err != nil {
			t.Fatalf("doctor returned %d, decode error %v", response.Code, err)
		}
		var count int
		for _, row := range report.Results {
			if row.ID != "gateway.site_config" {
				continue
			}
			count++
			if len(rows) == 0 {
				t.Fatal("doctor returned a row with no issues")
			}
			expected := rows[0]
			fields := map[string]any{"code": expected.Code, "count": float64(expected.Count)}
			if expected.Host != "" {
				fields["host"] = expected.Host
			}
			if row.Status != "warn" || !reflect.DeepEqual(row.Fields, fields) {
				t.Fatalf("unexpected doctor row %+v", row)
			}
		}
		if count != len(rows) {
			t.Fatalf("got %d site config rows, want %d", count, len(rows))
		}
	}
}

func TestAdminDoctorSiteConfigOperatorOnly(t *testing.T) {
	const host = "request-only.example"
	srv := rootDoctorServer(nil)
	t.Cleanup(srv.Close)
	srv.SetGatewayScopeReporter(&siteConfigDoctorSource{diagnostics: []gateway.SiteConfigDiagnostic{{
		Host: host, SiteConfigIssue: gateway.SiteConfigIssue{Code: "existing_not_enabled", Count: 1},
	}}})
	fixture := newScopedFixture(t, srv, 0)
	caller := fixture.add(t, "scoped-reader", []string{sidecar.ScopeAdminRead}, nil)

	operator := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	require.Equal(t, http.StatusOK, operator.Code)
	for _, value := range []string{"gateway.site_config", host, "existing_not_enabled"} {
		require.Contains(t, operator.Body.String(), value)
	}
	scoped := fixture.call(t, caller, http.MethodGet, "/admin/doctor", nil)
	require.Equal(t, http.StatusOK, scoped.status)
	for _, value := range []string{"gateway.site_config", host, "existing_not_enabled"} {
		require.NotContains(t, scoped.body, value)
	}
}

func TestAdminSiteScopeReportsConfigBlock(t *testing.T) {
	srv := NewServer(ServerConfig{AuthToken: "token"})
	report := testSiteScopeReport()
	want := gateway.ScopeReportSiteConfig{Present: true, Applied: false, Reason: "existing_not_enabled",
		Headers: []string{}, Issues: []string{"existing_not_enabled"}}
	report.SiteConfig = want
	srv.SetGatewayScopeReporter(&stubSiteScopeReporter{report: report})
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/sites/scope.example/scope", "token", "")
	var body struct {
		SiteConfig gateway.ScopeReportSiteConfig `json:"site_config"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); response.Code != http.StatusOK || err != nil {
		t.Fatalf("scope returned %d, decode error %v", response.Code, err)
	}
	if !reflect.DeepEqual(body.SiteConfig, want) {
		t.Fatalf("site_config = %+v, want %+v", body.SiteConfig, want)
	}
}

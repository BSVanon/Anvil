package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func discoveryCertificateMarks(t *testing.T, srv *Server) map[string]any {
	t.Helper()
	w := newRecorderRequest(srv, "/.well-known/x402", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("discovery = %d", w.Code)
	}
	var discovery struct {
		Endpoints []map[string]any `json:"endpoints"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &discovery); err != nil {
		t.Fatal(err)
	}
	marks := map[string]any{}
	for _, endpoint := range discovery.Endpoints {
		if mark, ok := endpoint["certificate_required"]; ok {
			marks[endpoint["method"].(string)+" "+endpoint["path"].(string)] = mark
		}
	}
	return marks
}

// Rule 7: discovery marks exactly the gated routes, additively.
func TestCertificatePaidDiscoveryMarksGatedRoutes(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status", "/tx/{txid}/beef"}})
	marks := discoveryCertificateMarks(t, h.srv)
	if len(marks) != 2 || marks["GET /status"] != true || marks["GET /tx/{txid}/beef"] != true {
		t.Fatalf("certificate_required marks = %v", marks)
	}
	if marks := discoveryCertificateMarks(t, newCertPaidHarness(t, certPaidOptions{}).srv); len(marks) != 0 {
		t.Fatalf("paths empty marked routes: %v", marks)
	}
}

func doctorCertificateRows(t *testing.T, srv *Server) []doctor.Result {
	t.Helper()
	w := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("doctor = %d", w.Code)
	}
	var report struct{ Results []doctor.Result }
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	var rows []doctor.Result
	for _, row := range report.Results {
		if row.ID == doctor.CertGatePaymentsID {
			rows = append(rows, row)
		}
	}
	return rows
}

// Doctor shows the gated path count and the gate's readiness and counters,
// with no identity or field value.
func TestCertificatePaidDoctorShowsCountsOnly(t *testing.T) {
	h := newCertPaidHarness(t, certPaidOptions{paths: []string{"/status", "/stats"}, sendCerts: true, revocable: true})
	if got := h.fetch(t, "/status"); got.status != http.StatusOK {
		t.Fatalf("paid request = %d %s", got.status, got.body)
	}
	rows := doctorCertificateRows(t, h.srv)
	if len(rows) != 1 || rows[0].Status != doctor.StatusOK {
		t.Fatalf("doctor rows = %+v", rows)
	}
	fields := rows[0].Fields
	if fields["paths"] != float64(2) || fields["ready"] != true || fields["verified"].(float64) < 1 {
		t.Fatalf("doctor fields = %v", fields)
	}
	raw, _ := json.Marshal(rows)
	if strings.Contains(string(raw), h.identity) || strings.Contains(string(raw), "member") {
		t.Fatalf("doctor row carries an identity or a field value: %s", raw)
	}

	if rows := doctorCertificateRows(t, newCertPaidHarness(t, certPaidOptions{}).srv); len(rows) != 0 {
		t.Fatalf("paths empty added a doctor row: %+v", rows)
	}
	unready := NewServer(withEarnings(t, ServerConfig{AuthToken: "token", DataDir: t.TempDir(),
		CertificateGate: CertificateAdmission{PaymentPaths: []string{"/status"}}}))
	t.Cleanup(unready.Close)
	if rows := doctorCertificateRows(t, unready); len(rows) != 1 || rows[0].Status != doctor.StatusFail || rows[0].Fields["ready"] != false {
		t.Fatalf("a gate that cannot admit is not failed: %+v", rows)
	}
	requireCoded(t, unready.plainGet(t, "/status"), http.StatusUnauthorized, "ERR_BRC31_REQUIRED")
}

func (s *Server) plainGet(t *testing.T, path string) certPaidResponse {
	t.Helper()
	w := newRecorderRequest(s, path, nil)
	return certPaidResponse{status: w.Code, header: w.Header(), body: w.Body.String()}
}

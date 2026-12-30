package gateway

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/errclass"
)

func TestSitesFileDiagnosticReasons(t *testing.T) {
	for _, tc := range []struct{ name, body, reason string }{
		{"invalid record", "invalid private-marker\n", "ERR_GATEWAY_SITE_INVALID"},
		{"overlong line", "# private-marker " + strings.Repeat("x", 80<<10), "sites file line too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseSitesFile([]byte(tc.body)); errclass.Reason(err) != tc.reason {
				t.Errorf("parser reason = %q, want %q", errclass.Reason(err), tc.reason)
			}
			var logs bytes.Buffer
			path := filepath.Join(t.TempDir(), "sites")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			NewAllowlist(path, "", slog.New(slog.NewJSONHandler(&logs, nil)))
			requireDiagnosticReason(t, &logs, tc.reason)
		})
	}
}

func TestRevocationCleanupDiagnosticReasons(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"overlong line", "sites file line too long"},
		{"lock", "lock registrations file"},
		{"write", "write registrations file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			path := filepath.Join(t.TempDir(), "private-marker")
			r := &Registrar{path: path, logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			switch tc.name {
			case "overlong line":
				if err := os.WriteFile(path, []byte(strings.Repeat("x", 80<<10)), 0600); err != nil {
					t.Fatal(err)
				}
			case "lock":
				if err := os.Symlink("missing", path+".lock"); err != nil {
					t.Fatal(err)
				}
			case "write":
				_, _, err := r.update(func([]string, []registeredDomain) ([]string, int, string) {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
					return []string{"domain example.org"}, http.StatusOK, ""
				})
				if got := errclass.Reason(err); got != tc.reason {
					t.Errorf("write reason = %q, want %q", got, tc.reason)
				}
				return
			}
			r.removeIdentity("unused")
			requireDiagnosticReason(t, &logs, tc.reason)
		})
	}
}

type diagnosticVersions struct {
	DefaultVersions
	err error
}

func (v diagnosticVersions) Latest(string) (string, error) { return "", v.err }

func (v diagnosticVersions) ResolveVersion(string, int) (string, string, bool, error) {
	return "", "", false, v.err
}

func (v diagnosticVersions) ResolveVersionAt(string, int) (content.VersionLocation, error) {
	return content.VersionLocation{}, v.err
}

func TestGatewayVersionDiagnosticReasons(t *testing.T) {
	for _, tc := range []struct {
		reason string
		err    error
		status int
	}{
		{"origin_not_tracked", content.ErrNotTracked, http.StatusNotFound},
		{"sequence_not_found", content.ErrNoVersion, http.StatusNotFound},
		{"read version locator", errclass.Fixed("read version locator"), http.StatusBadGateway},
		{"check best-chain anchors", errclass.Fixed("check best-chain anchors"), http.StatusBadGateway},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			sh := &SiteHandler{logger: logger, counters: &Counters{}}
			versions := diagnosticVersions{err: fmt.Errorf("private-marker: %w", tc.err)}
			origin := testOutpoint(3011, 0)
			w := httptest.NewRecorder()
			sh.serveVersionWithVersions(w, httptest.NewRequest(http.MethodGet, "/", nil), origin, 1, versions)
			if w.Code != tc.status {
				t.Errorf("version status = %d, want %d", w.Code, tc.status)
			}
			requireDiagnosticReason(t, &logs, tc.reason)

			if tc.status == http.StatusBadGateway {
				logs.Reset()
				index := NewScopeIndex(ScopeIndexConfig{Versions: versions, Logger: logger})
				index.poll(pollJob{origin: origin}, time.Unix(3600, 0))
				requireDiagnosticReason(t, &logs, tc.reason)
			}
		})
	}
}

func requireDiagnosticReason(t *testing.T, logs *bytes.Buffer, reason string) {
	t.Helper()
	if got := logs.String(); !strings.Contains(got, `"reason":"`+reason+`"`) || strings.Contains(got, "private-marker") {
		t.Errorf("log = %q, want fixed reason %q", got, reason)
	}
}

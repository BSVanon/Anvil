package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
)

func TestIdentityEvidenceBootDisabledClock(t *testing.T) {
	// Startup calls os.Exit on initialization errors, so run both cases in children.
	const modeKey, dirKey = "ANVIL_TEST_IDENTITY_CLOCK_MODE", "ANVIL_TEST_IDENTITY_CLOCK_DIR"
	if mode := os.Getenv(modeKey); mode != "" {
		rt := identityEvidenceRuntime(t, os.Getenv(dirKey))
		defer rt.close()
		rt.cfg.Overlay.BuiltinTopics = []string{topics.UHRPTopicName}
		if mode == "enabled" {
			rt.cfg.Overlay.BuiltinTopics = append(rt.cfg.Overlay.BuiltinTopics, topics.IdentityTopicName)
		}
		rt.wireServices()
		require.Nil(t, rt.identityLookup)

		status := httptest.NewRecorder()
		rt.srv.Handler().ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/status", nil))
		require.Equal(t, http.StatusOK, status.Code)
		require.Contains(t, status.Body.String(), `"identity_evidence":{"state":"closed"}`)

		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
		request.Header.Set("Authorization", "Bearer "+faultOperatorToken)
		rt.srv.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var report doctor.Report
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))
		for _, row := range report.Results {
			if row.ID == doctor.IdentityEvidenceID {
				require.Equal(t, doctor.StatusSkipped, row.Status)
				require.Equal(t, doctor.CodeNotConfigured, row.Code)
				require.Equal(t, map[string]any{"state": health.IdentityEvidenceClosed, "reason": "manager_disabled"}, row.Fields)
				return
			}
		}
		t.Fatal("doctor omitted the identity evidence row")
	}

	for _, mode := range []string{"disabled", "enabled"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			db := openIdentityEvidenceBootDB(t, dir)
			require.NoError(t, db.Put([]byte("lk_identity:clock"), []byte{1}, nil))
			require.NoError(t, db.Close())
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIdentityEvidenceBootDisabledClock$")
			cmd.Env = append(environmentWithout(modeKey, dirKey), modeKey+"="+mode, dirKey+"="+dir)
			out, err := cmd.CombinedOutput()
			if mode == "enabled" {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				require.Equal(t, 1, exit.ExitCode(), "%s", out)
				require.Contains(t, string(out), "identity lookup initialization failed. Check node.data_dir/overlay")
				return
			}
			require.NoError(t, err, "%s", out)
		})
	}
}

package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

const privateSPVDetail = "open /var/lib/anvil/headers/CURRENT: denied"

type failingSPVTracker struct{}

func (failingSPVTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, errors.New(privateSPVDetail)
}

func (failingSPVTracker) CurrentHeight(context.Context) (uint32, error) {
	return 999999, nil
}

func TestBroadcastAndStatsHideSPVVerificationError(t *testing.T) {
	srv := testServer(t)
	srv.validator = spv.NewValidator(failingSPVTracker{})

	broadcast := httptest.NewRecorder()
	srv.handleBroadcast(broadcast, httptest.NewRequest(http.MethodPost, "/broadcast", bytes.NewReader(buildTestBEEF(t))))
	if broadcast.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broadcast = %d %s", broadcast.Code, broadcast.Body.String())
	}
	if strings.Contains(broadcast.Body.String(), privateSPVDetail) || strings.Contains(broadcast.Body.String(), "/var/lib/anvil") {
		t.Fatalf("broadcast exposed verification detail: %s", broadcast.Body.String())
	}
	if !strings.Contains(broadcast.Body.String(), `"message":"BEEF verification: BEEF did not verify"`) {
		t.Fatalf("broadcast fixed message missing: %s", broadcast.Body.String())
	}

	// The validation detail is the operator view's: the public /stats carries
	// none of it, the operator's carries the fixed text only.
	publicStats := httptest.NewRecorder()
	srv.handleStats(publicStats, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if strings.Contains(publicStats.Body.String(), "last_error") {
		t.Fatalf("public stats carries the SPV last_error: %s", publicStats.Body.String())
	}
	stats := httptest.NewRecorder()
	operatorReq := httptest.NewRequest(http.MethodGet, "/stats", nil)
	operatorReq.Header.Set("X-Anvil-Auth", "test-token")
	srv.handleStats(stats, operatorReq)
	if stats.Code != http.StatusOK {
		t.Fatalf("stats = %d %s", stats.Code, stats.Body.String())
	}
	if strings.Contains(stats.Body.String(), privateSPVDetail) || strings.Contains(stats.Body.String(), "/var/lib/anvil") {
		t.Fatalf("stats exposed verification detail: %s", stats.Body.String())
	}
	if !strings.Contains(stats.Body.String(), `"last_error":"BEEF verification: BEEF did not verify"`) {
		t.Fatalf("stats fixed last_error missing: %s", stats.Body.String())
	}
}

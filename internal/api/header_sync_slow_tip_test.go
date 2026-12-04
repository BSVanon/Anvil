package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

func TestAdminDoctorAllowsSlowTipAfterRecentSuccessfulSync(t *testing.T) {
	srv := testServer(t)
	previous, err := srv.headerStore.HashAtHeight(0)
	if err != nil {
		t.Fatal(err)
	}
	root := &chainhash.Hash{}
	tipTime := time.Now().Add(-40 * time.Minute)
	header := wire.NewBlockHeader(1, previous, root, 0x1d00ffff, uint32(tipTime.Unix()))
	if err := srv.headerStore.AddHeaders(1, []*wire.BlockHeader{header}); err != nil {
		t.Fatal(err)
	}
	srv.headerSyncStatus = func() headers.SyncStats {
		return headers.SyncStats{LastSuccessAt: time.Now().UTC().Format(time.RFC3339), LastTip: 1}
	}
	if !srv.headersInSync() {
		t.Fatal("recent successful matching sync was unhealthy for a forty-minute-old tip")
	}

	recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "test-token", "")
	var response struct {
		Results []doctor.Result `json:"results"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatalf("doctor response=%d %s", recorder.Code, recorder.Body.String())
	}
	assertDoctorStatus(t, response.Results, "headers.sync_lag", doctor.StatusOK)
}

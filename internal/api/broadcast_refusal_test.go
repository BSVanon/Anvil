package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestBroadcastARCRefusalIsRejectedAndTipRecorderReleases is a loopback test
// for the full /broadcast?arc=true refusal path and the free tip-update seam.
func TestBroadcastARCRefusalIsRejectedAndTipRecorderReleases(t *testing.T) {
	mockARC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(465)
		_, _ = w.Write([]byte(`{"title":"fee too low"}`))
	}))
	t.Cleanup(mockARC.Close)

	srv := testServerWithARC(t, mockARC.URL)
	beef := buildValidBEEF(t)
	req := httptest.NewRequest(http.MethodPost, "/broadcast?arc=true", bytes.NewReader(beef))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	var resp BroadcastResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("broadcast response = %d %s", w.Code, w.Body.String())
	}
	if resp.Status != BroadcastStatusRejected || resp.ARC == nil || !resp.ARC.Submitted || resp.ARC.TxStatus != "REJECTED" {
		t.Fatalf("ARC refusal was not public rejection: %+v", resp)
	}

	recorder := &broadcastRecorder{ResponseWriter: httptest.NewRecorder()}
	recorder.WriteHeader(w.Code)
	_, _ = recorder.Write(w.Body.Bytes())
	if recorder.succeeded(resp.TxID) {
		t.Fatal("tip recorder accepted a broadcaster refusal")
	}
}

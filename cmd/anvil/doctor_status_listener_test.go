package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doctorStatusServer(t *testing.T, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// Every doctor read of the node's own /status checks who owns the listener
// first: a listener the node's user did not run is not taken for the node.
func TestDoctorStatusReadsRefuseAForeignListener(t *testing.T) {
	_, _, _ = foreignListenerSetup(t)
	body := `{"version":"9.9.9","headers":{"height":5,"sync_lag_secs":9,"sync":{"last_error":"prev hash mismatch"}}}`
	apiURL := doctorStatusServer(t, body)

	if _, err := doctorStatusProbe(apiURL); err == nil || !errors.Is(err, errForeignListener) {
		t.Errorf("doctorStatusProbe err = %v, want the foreign listener refusal", err)
	}
	if version := doctorRunningVersion(apiURL); version != "" {
		t.Errorf("doctorRunningVersion = %q from a foreign listener", version)
	}
	if _, _, have := checkHeaderSyncHealth(apiURL); have {
		t.Error("checkHeaderSyncHealth read a foreign listener")
	}
	if _, have := fetchHeaderIntegrity(apiURL); have {
		t.Error("fetchHeaderIntegrity read a foreign listener")
	}
}

// The listener the node's own user runs is read as before.
func TestDoctorStatusReadsAnswerFromTheNodesOwnListener(t *testing.T) {
	apiURL := doctorStatusServer(t, `{"version":"v9.9.9","headers":{"height":5,"sync_lag_secs":9,"sync":{"last_error":"prev hash mismatch"}}}`)
	if version := doctorRunningVersion(apiURL); version != "9.9.9" {
		t.Errorf("doctorRunningVersion = %q", version)
	}
	if lag, msg, have := checkHeaderSyncHealth(apiURL); !have || lag != 9 || msg != "prev hash mismatch" {
		t.Errorf("checkHeaderSyncHealth = %d %q %v", lag, msg, have)
	}
	if st, have := fetchHeaderIntegrity(apiURL); !have || st.Headers.Height != 5 {
		t.Errorf("fetchHeaderIntegrity = %+v %v", st, have)
	}
}

// An answer past the read bound is not parsed: a node, or whatever answers in
// its place, cannot make the doctor buffer an unbounded body.
func TestDoctorStatusReadsAreBounded(t *testing.T) {
	apiURL := doctorStatusServer(t, `{"version":"9.9.9","pad":"`+strings.Repeat("x", doctorStatusMaxBody+1024)+`"}`)
	if version := doctorRunningVersion(apiURL); version != "" {
		t.Errorf("doctorRunningVersion = %q from an oversize answer", version)
	}
	if _, _, have := checkHeaderSyncHealth(apiURL); have {
		t.Error("checkHeaderSyncHealth parsed an oversize answer")
	}
	if _, have := fetchHeaderIntegrity(apiURL); have {
		t.Error("fetchHeaderIntegrity parsed an oversize answer")
	}
}

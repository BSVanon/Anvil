package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// baseRecoveryRequest is one header-paid request whose recovery record the
// base code (84708827) wrote into testdata/base_recovery_84708827.
type baseRecoveryRequest struct {
	txid, target, contentType string
	body                      []byte
}

var baseRecoveryRequests = []baseRecoveryRequest{
	{"11" + string(bytes.Repeat([]byte("11"), 31)), "/broadcast", "application/octet-stream", []byte("base raw beef bytes")},
	{"22" + string(bytes.Repeat([]byte("22"), 31)), "/broadcast?arc=true", "application/json", []byte(`{"beef":"0100"}`)},
	{"33" + string(bytes.Repeat([]byte("33"), 31)), "/data", "application/json", []byte(`{"topic":"base:record"}`)},
}

func (b baseRecoveryRequest) headerRequest() *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://node.invalid"+b.target, bytes.NewReader(b.body))
	r.Header.Set("Content-Type", b.contentType)
	r.Header.Set(HeaderBSVPayment, `{"derivationPrefix":"p","derivationSuffix":"s","transaction":"AA=="}`)
	return withBRC105BodyHash(r, b.body)
}

// TestWriteBaseRecoveryRecords writes the records with whatever tree it runs
// on. Run it on a git archive of 84708827 only:
//
//	ANVIL_WRITE_BASE_RECORDS=<dir> go test ./internal/api -run TestWriteBaseRecoveryRecords
func TestWriteBaseRecoveryRecords(t *testing.T) {
	dir := os.Getenv("ANVIL_WRITE_BASE_RECORDS")
	if dir == "" {
		t.Skip("set ANVIL_WRITE_BASE_RECORDS to write base recovery records")
	}
	store, err := openBRC105RecoveryStore(t.TempDir())
	require.NoError(t, err)
	for _, b := range baseRecoveryRequests {
		require.NoError(t, store.reserve())
		name, err := store.save(brc105RecoveryRecord{TxID: b.txid, BEEF: []byte{1}, Derivation: "sealed",
			Request: brc105RecoveryBinding(b.headerRequest()), Price: 10})
		require.NoError(t, err)
		raw, err := os.ReadFile(filepath.Join(store.dir, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, b.txid+"-base.json"), raw, 0o644))
	}
}

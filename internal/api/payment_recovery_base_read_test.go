package api

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Fix 1 item 7: a /broadcast or POST /data recovery record written by the
// base code (84708827) still loads after the upgrade, and still matches its
// request: the header retry as before, and the multipart form of the same
// call. A different body matches neither.
func TestBaseRecoveryRecordsLoadAndMatch(t *testing.T) {
	dataDir := t.TempDir()
	store, err := openBRC105RecoveryStore(dataDir)
	require.NoError(t, err)
	for _, b := range baseRecoveryRequests {
		raw, err := os.ReadFile(filepath.Join("testdata/base_recovery_84708827", b.txid+"-base.json"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(store.dir, b.txid+"-0000000000000000.json"), raw, 0o600))
	}
	store, err = openBRC105RecoveryStore(dataDir) // a restart counts them
	require.NoError(t, err)
	for _, b := range baseRecoveryRequests {
		_, rec, ok := store.lookup(b.txid)
		require.True(t, ok, b.target)
		require.False(t, rec.hasLargeRecordBinding())
		require.True(t, rec.matchesRequest(b.headerRequest()), "%s: header retry", b.target)

		form := sdk411PaidStep(sdk411StepOf("POST", b.target, b.contentType, b.body), "multipart",
			`{"derivationPrefix":"p","derivationSuffix":"s","transaction":"AA=="}`)
		multipart, ok := sdk411HandlerRequest(t, form)
		require.True(t, ok)
		require.True(t, rec.matchesRequest(multipart), "%s: multipart retry", b.target)

		other := sdk411StepOf("POST", b.target, b.contentType, append([]byte("x"), b.body...))
		otherHeader, _ := sdk411HandlerRequest(t, sdk411PaidStep(other, "header", `{"derivationPrefix":"p"}`))
		require.False(t, rec.matchesRequest(otherHeader))
	}
}

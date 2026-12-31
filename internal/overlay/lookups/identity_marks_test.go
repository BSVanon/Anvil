package lookups

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentityMarkValues(t *testing.T) {
	for _, code := range []identityWithholdCode{identityReplayedAfterSpend, identityRevelationRevoked, identityNotIdentity, identityRefused} {
		got, ok := decodeIdentityWithheld([]byte(`{"code":"` + string(code) + `"}`))
		require.True(t, ok)
		require.Equal(t, code, got)
	}
	for _, body := range []string{"", `{"code":"other","extra":1}`, `{"code":"other"}`, `{"code":null}`,
		`{"Code":"refused"}`, `{"code":"refused","extra":1}`, `{"code":"refused","code":"not_identity"}`, `{"code":"refused"}{}`} {
		_, ok := decodeIdentityWithheld([]byte(body))
		require.False(t, ok, "%q", body)
	}
	require.True(t, decodeIdentityNotCurrent([]byte{}))
	require.False(t, decodeIdentityNotCurrent([]byte(" ")))
	require.False(t, decodeIdentityNotCurrent([]byte("{}")))

	for body, at := range map[string]int64{`{"at":0}`: 0, `{"at":9223372036854775807}`: math.MaxInt64} {
		mark, ok := decodeIdentityTombstone([]byte(body))
		require.True(t, ok)
		require.Equal(t, at, mark.At)
	}
	for _, body := range []string{"", `{}`, `{"at":-1}`, `{"at":1.0}`, `{"at":"1"}`, `{"at":null}`, `{"at":9223372036854775808}`,
		`{"At":1}`, `{"at":1,"extra":1}`, `{"at":1,"at":2}`, `{"at":1}{}`} {
		_, ok := decodeIdentityTombstone([]byte(body))
		require.False(t, ok, "%q", body)
	}
}

func TestIdentityWriterMalformedMarkFailsClosed(t *testing.T) {
	w := openIdentityWriter(t, t.TempDir())
	op, rec := publicWriterRecord(t, w, 35)
	fault := writerFaultDB(w)
	rev := writerRevision(t, w)
	suffix := keySuffix(op)
	key := []byte(identityWithheldPrefix + suffix)
	_, present, err := w.readWithheld(suffix)
	require.NoError(t, err)
	require.False(t, present)

	for _, body := range []string{`{"code":"other","extra":1}`, ""} {
		require.NoError(t, w.db.Put(key, []byte(body), nil))
		code, present, err := w.readWithheld(suffix)
		require.NoError(t, err)
		require.True(t, present)
		require.Empty(t, code)
		before, writes, clock := identityWriterRows(t, w.db), fault.writes, w.clock.value
		for _, keepTime := range []bool{false, true} {
			require.ErrorIs(t, w.write(op, rec, rev, keepTime), errIdentityWithheld)
			require.Equal(t, writes, fault.writes)
			require.Equal(t, clock, w.clock.value)
			require.Equal(t, before, identityWriterRows(t, w.db))
		}
	}
	require.NoError(t, w.clear(op, rec, rev))
	require.NotContains(t, identityWriterRows(t, w.db), string(key))
}

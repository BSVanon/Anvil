package lookups

import (
	"encoding/base64"

	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/sidecar"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func TestIdentityExactHandleCandidates(t *testing.T) {
	f := NewIdentityServeFixture(t)
	tx, subject, certifier := IdentityServeCertificate(t, 18)
	older := f.Admit(t, tx, false)
	read := func(maxRows int) (HandleCandidates, error) {
		// Even when given a member context the resolver sees the public view.
		ctx := provenance.WithRequester(t.Context(), provenance.RequesterMember)
		return f.Service.ExactHandleCandidates(ctx, certifier, "example.test", "ex-ample", maxRows)
	}
	result, err := read(1)
	require.ErrorIs(t, err, sidecar.ErrLookupUnavailable)
	require.Empty(t, result.Rows)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	result, err = read(1)
	require.NoError(t, err)
	require.False(t, result.Overflow)
	require.False(t, result.Incomplete)
	require.Len(t, result.Rows, 1)
	require.Equal(t, *older, result.Rows[0].Outpoint)
	require.Equal(t, subject, result.Rows[0].Subject)
	require.Positive(t, result.Rows[0].AdmittedAt)

	newer := f.Admit(t, IdentityServeCopy(t, tx, 2), false)
	protected := f.Admit(t, IdentityServeCopy(t, tx, 3), false)
	withheld := f.Admit(t, IdentityServeCopy(t, tx, 4), false)
	f.WithholdMark(t, withheld, `{"code":"revelation_revoked"}`)
	// Inject a stale hnd key and a marker-protected primary, so exclusion
	// depends on the public light check as well as the writer's policy.
	putIdentityEventRow(t, f.DB, "prot3:"+writerIdentityTopic+":"+keySuffix(protected), nil)
	result, err = read(1)
	require.NoError(t, err)
	require.True(t, result.Overflow)
	require.False(t, result.Incomplete)
	require.Len(t, result.Rows, 1)
	require.Equal(t, *newer, result.Rows[0].Outpoint)
	result, err = read(2)
	require.NoError(t, err)
	require.False(t, result.Overflow)
	require.False(t, result.Incomplete)
	require.Len(t, result.Rows, 2)
	require.Equal(t, *older, result.Rows[1].Outpoint)

	t.Run("iterator", func(t *testing.T) {
		failIdentitySnapshot(t, f.Service, "", 2)
		got, err := read(2)
		require.ErrorIs(t, err, errIdentitySnapshotTest)
		require.ErrorIs(t, err, storage.ErrRead)
		require.Empty(t, got.Rows)
	})
	t.Run("lookahead Get", func(t *testing.T) {
		failIdentitySnapshot(t, f.Service, identityItemPrefix+keySuffix(older), -1)
		got, err := read(1)
		require.ErrorIs(t, err, errIdentitySnapshotTest)
		require.Empty(t, got.Rows)
	})

	prefix := identityHandlePrefix + identityHandleLookupDigest(certifier, "example.test", "ex-ample") + ":"
	t.Run("malformed key", func(t *testing.T) {
		key := prefix + "bad"
		putIdentityEventRow(t, f.DB, key, nil)
		t.Cleanup(func() { require.NoError(t, f.DB.Delete([]byte(key), nil)) })
		got, err := read(2)
		require.NoError(t, err)
		require.True(t, got.Incomplete)
		require.Len(t, got.Rows, 2)
	})
	itemKey := identityItemPrefix + keySuffix(older)
	item, err := f.DB.Get([]byte(itemKey), nil)
	require.NoError(t, err)
	for name, body := range map[string][]byte{
		"missing":    nil,
		"unreadable": []byte("corrupt"),
		"mismatched": []byte(strings.Replace(string(item), identityHandleType, strings.ToLower(identityHandleType), 1)),
	} {
		t.Run(name, func(t *testing.T) {
			if body == nil {
				require.NoError(t, f.DB.Delete([]byte(itemKey), nil))
			} else {
				putIdentityEventRow(t, f.DB, itemKey, body)
			}
			got, err := read(1)
			require.NoError(t, err)
			require.True(t, got.Incomplete)
			require.False(t, got.Overflow)
			require.Len(t, got.Rows, 1)
			require.Equal(t, *newer, got.Rows[0].Outpoint)
		})
	}
}

func TestIdentityExactHandleCandidatesTypeSpelling(t *testing.T) {
	f := NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	exact, _ := ec.PrivateKeyFromBytes([]byte{3})
	alternate, _ := ec.PrivateKeyFromBytes([]byte{6})
	certifier, _ := ec.PrivateKeyFromBytes([]byte{4})
	alternateType := strings.TrimSuffix(identityHandleType, "8=") + "9="
	exactBytes, err := base64.StdEncoding.DecodeString(identityHandleType)
	require.NoError(t, err)
	alternateBytes, err := base64.StdEncoding.DecodeString(alternateType)
	require.NoError(t, err)
	require.Equal(t, exactBytes, alternateBytes)

	tx, rec := signedIdentityFixture(t, exact, certifier, identityHandleType, 51)
	selected := f.Admit(t, tx, false)
	tx, other := signedIdentityFixture(t, alternate, certifier, alternateType, 52)
	require.NotEqual(t, rec.IdentityKey, other.IdentityKey)
	stale := f.Admit(t, tx, false)
	body, err := f.DB.Get([]byte(identityItemPrefix+keySuffix(stale)), nil)
	require.NoError(t, err)
	stored := decodeIdentityRecord(body, keySuffix(stale)).v2
	require.NotNil(t, stored)
	require.Equal(t, alternateType, stored.CertType)

	read := func(incomplete bool) {
		t.Helper()
		got, err := f.Service.ExactHandleCandidates(t.Context(), rec.CertifierKey, "example.test", "ex-ample", 1)
		require.NoError(t, err)
		require.Equal(t, incomplete, got.Incomplete)
		require.False(t, got.Overflow)
		require.Len(t, got.Rows, 1)
		require.Equal(t, *selected, got.Rows[0].Outpoint)
		require.Equal(t, rec.IdentityKey, got.Rows[0].Subject)
	}
	read(false)
	order, err := identityOrderKey(stored.AdmittedAt, stale)
	require.NoError(t, err)
	putIdentityEventRow(t, f.DB, identityHandlePrefix+identityHandleDigest(rec)+":"+string(order), nil)
	read(true)
}

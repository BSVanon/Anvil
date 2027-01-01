package lookups

import (
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/stretchr/testify/require"
)

func TestIdentityQuerySkipsAndCountsIndexDrift(t *testing.T) {
	f := NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, rec := writerCertificate(t, identityHandleType, 98)
	point := f.Admit(t, tx, false)
	body, err := f.DB.Get([]byte(identityItemPrefix+keySuffix(point)), nil)
	require.NoError(t, err)
	current := decodeIdentityRecord(body, keySuffix(point)).v2
	require.NotNil(t, current)
	order := string(mustIdentityOrder(t, current.AdmittedAt, point))
	wrongSubject := "02bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	wrongCertifier := "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rows := []struct {
		query map[string]any
		key   string
	}{
		{map[string]any{"identityKey": wrongSubject}, identityV2Prefix + "sub:" + wrongSubject + ":" + order},
		{map[string]any{"certifiers": []string{wrongCertifier, rec.CertifierKey, rec.CertifierKey}}, identityV2Prefix + "crt:" + wrongCertifier + ":" + order},
		{map[string]any{"serialNumber": "different"}, identityV2Prefix + "ser:" + identityDigest("different") + ":" + order},
		{map[string]any{"identityKey": rec.IdentityKey}, identityV2Prefix + "sub:" + rec.IdentityKey + ":" + string(mustIdentityOrder(t, current.AdmittedAt+1, point))},
	}
	for i, row := range rows {
		putIdentityEventRow(t, f.DB, row.key, nil)
		before := identitySelectorMismatchSkipped.Load()
		raw, err := json.Marshal(row.query)
		require.NoError(t, err)
		answer, err := f.SelectIdentity(t.Context(), &lookup.LookupQuestion{Service: topics.IdentityLookupServiceName, Query: raw})
		require.NoError(t, err)
		require.Equal(t, before+1, identitySelectorMismatchSkipped.Load(), row.query)
		if i == 1 || i == 3 {
			require.Len(t, answer.Formulas, 1)
			require.Equal(t, point, answer.Formulas[0].Outpoint)
		} else {
			require.Empty(t, answer.Formulas)
		}
	}
}

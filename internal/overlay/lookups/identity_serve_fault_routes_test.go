package lookups_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/stretchr/testify/require"
)

func TestIdentityServeReadFailure(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	tx, subject, _ := lookups.IdentityServeCertificate(t, 16)
	first := f.Admit(t, tx, false)
	tx, _, _ = lookups.IdentityServeCertificate(t, 17)
	newer := f.Admit(t, tx, false)
	mux := identityRoutes(f)
	query := topics.IdentityLookupQuery{IdentityKey: subject}
	wth := fmt.Sprintf("lk_identity:v2:wth:%s:%d", first.Txid.String(), first.Index)
	f.FailSnapshotRead(t, wth)
	for _, wire := range identityWires {
		res := identityRequest(t, mux, wire, identityService, query, "", false)
		require.Equal(t, http.StatusBadRequest, res.Code, wire)
		assertIdentityRouteError(t, wire, res, "lookup failed")
		require.Empty(t, res.Header().Get(lookupguard.TruncatedHeader), wire)
	}
	// The row ahead of a cursor need not be eligibility-checked again.
	for _, wire := range []string{"json", "legacy", "aggregate"} {
		res := identityRequest(t, mux, wire, identityService, query, "2", false)
		require.Empty(t, identityPoints(t, wire, res), wire)
		res = identityRequest(t, mux, wire, identityService, topics.IdentityLookupQuery{Outpoint: newer.String()}, "", false)
		require.Equal(t, []string{newer.String()}, identityPoints(t, wire, res), wire)
	}
}

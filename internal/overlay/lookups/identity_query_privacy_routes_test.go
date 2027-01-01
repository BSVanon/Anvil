package lookups_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestIdentityQueryHiddenTailHeaders(t *testing.T) {
	f := newIdentityQueryFixture(t, 10_004)
	subject := queryKeys.Replace("M")
	prefix := "lk_identity:v2:sub:" + subject + ":"
	tails := f.points[10_004:]
	tailKey := func(point string) []byte {
		return fmt.Appendf(nil, "%s%016x:%s", prefix, math.MaxInt64-1, strings.Replace(point, ".", ":", 1))
	}
	for _, point := range tails {
		require.NoError(t, f.DB.Delete(tailKey(point), nil))
	}
	request := func(t *testing.T, wire, cursor string) *httptest.ResponseRecorder {
		t.Helper()
		query := json.RawMessage(fmt.Sprintf(`{"identityKey":%q}`, subject))
		return identityRequest(t, f.mux, wire, identityService, query, cursor, true)
	}
	control := make(map[string]*httptest.ResponseRecorder)
	for _, wire := range queryWires {
		res := request(t, wire, "")
		require.Equal(t, f.points[4:10_004], identityPoints(t, wire, res))
		require.NotContains(t, res.Header(), lookupguard.TruncatedHeader)
		require.NotContains(t, res.Header(), lookupguard.CursorHeader)
		control[wire] = res
	}
	protected := []byte("prot3:tm_identity:" + strings.Replace(tails[0], ".", ":", 1))
	require.NoError(t, f.DB.Put(protected, nil, nil))
	for i, state := range []string{"protected", "withheld", "spent"} {
		t.Run(state, func(t *testing.T) {
			point := tails[i]
			op, err := transaction.OutpointFromString(point)
			require.NoError(t, err)
			switch state {
			case "withheld":
				f.WithholdMark(t, op, `{"code":"revelation_revoked"}`)
			case "spent":
				require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{op}, topics.IdentityTopicName, &chainhash.Hash{4}))
			}
			key := tailKey(point)
			require.NoError(t, f.DB.Put(key, nil, nil))
			t.Cleanup(func() { require.NoError(t, f.DB.Delete(key, nil)) })
			for _, wire := range queryWires {
				res := request(t, wire, "")
				assert.Equal(t, control[wire].Code, res.Code, wire)
				assert.Equal(t, control[wire].Body.Bytes(), res.Body.Bytes(), wire)
				assert.Equal(t, control[wire].Header().Values(lookupguard.TruncatedHeader), res.Header().Values(lookupguard.TruncatedHeader), wire)
				assert.Equal(t, control[wire].Header().Values(lookupguard.CursorHeader), res.Header().Values(lookupguard.CursorHeader), wire)
			}
		})
	}
	t.Run("live after hidden", func(t *testing.T) {
		for _, point := range []string{tails[0], tails[3]} {
			key := tailKey(point)
			require.NoError(t, f.DB.Put(key, nil, nil))
			t.Cleanup(func() { require.NoError(t, f.DB.Delete(key, nil)) })
		}
		for _, wire := range queryWires {
			res := request(t, wire, "")
			require.Equal(t, http.StatusOK, res.Code)
			require.Equal(t, control[wire].Body.Bytes(), res.Body.Bytes(), wire)
			require.Equal(t, "true", res.Header().Get(lookupguard.TruncatedHeader), wire)
			cursor := res.Header().Get(lookupguard.CursorHeader)
			require.Equal(t, "10000", cursor, wire)
			require.Equal(t, []string{tails[3]}, identityPoints(t, wire, request(t, wire, cursor)))
		}
	})

	// An ineligible tail consumes the examination budget. Exactly 50,000
	// candidates proves exhaustion; another candidate prevents that proof.
	batch := new(leveldb.Batch)
	for i := range 40_000 {
		batch.Put(fmt.Appendf(nil, "%sZ%05d", prefix, i), nil)
	}
	require.NoError(t, f.DB.Write(batch, nil))
	for _, wire := range queryWires {
		res := request(t, wire, "")
		require.Equal(t, http.StatusOK, res.Code)
		assert.NotContains(t, res.Header(), lookupguard.TruncatedHeader, wire)
		assert.NotContains(t, res.Header(), lookupguard.CursorHeader, wire)
	}
	require.NoError(t, f.DB.Put([]byte(prefix+"ZZ"), nil, nil))
	for _, wire := range queryWires {
		res := request(t, wire, "")
		require.Equal(t, http.StatusOK, res.Code)
		require.Equal(t, "true", res.Header().Get(lookupguard.TruncatedHeader), wire)
		require.Equal(t, "10000", res.Header().Get(lookupguard.CursorHeader), wire)
	}
}

func TestIdentityQueryExactRefusalWhilePending(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	mux := identityRoutes(f)
	for _, wire := range []string{"json", "legacy", "json-complete", "legacy-complete"} {
		t.Run(wire, func(t *testing.T) {
			for _, value := range []string{"null", "1", "{}", "false", `"1"`, `1,"exactVersion":null`} {
				query := json.RawMessage(`{"exactVersion":` + value + "}")
				res := identityRequest(t, mux, wire, identityService, query, "", false)
				assert.Equal(t, http.StatusBadRequest, res.Code, string(query))
				assert.Contains(t, res.Body.String(), `"code":"bad_exact_query"`, string(query))
				assert.Empty(t, res.Header().Get("Retry-After"), string(query))
			}
			for _, query := range []string{`{"identityKey":` + strconv.Quote(queryKeys.Replace("K")) + "}", "{}"} {
				res := identityRequest(t, mux, wire, identityService, json.RawMessage(query), "", false)
				require.Equal(t, http.StatusServiceUnavailable, res.Code, query)
				require.Equal(t, "3", res.Header().Get("Retry-After"), query)
				assertIdentityRouteError(t, wire, res, "lookup service temporarily unavailable")
			}
		})
	}
}

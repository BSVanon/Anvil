package lookups_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/stretchr/testify/require"
)

const identityService = topics.IdentityLookupServiceName

var identityWires = []string{"json", "binary", "aggregate", "legacy", "legacy-complete"}

func identityRoutes(f lookups.IdentityServeFixture) *http.ServeMux {
	eng := engine.NewEngine(&engine.Config{Storage: f.Store, LookupServices: map[string]engine.LookupService{
		identityService: f.Service, topics.UHRPLookupServiceName: lookups.NewUHRPLookupService(f.DB),
	}})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /lookup", v3engine.NewHandlers(eng).Lookup)
	shim := &legacyshim.Shim{Engine: eng}
	shim.Register(mux, nil)
	return mux
}

func identityRequest(t *testing.T, mux http.Handler, wire, service string, query any, cursor string, public bool) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"service": service, "query": query})
	require.NoError(t, err)
	path := "/lookup"
	if wire == "legacy" || wire == "legacy-complete" {
		path = "/overlay/query"
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(t.Context())
	if public {
		req = req.WithContext(provenance.WithRequester(req.Context(), provenance.RequesterPublic))
	}
	if wire == "binary" || wire == "aggregate" {
		req.Header.Set("x-aggregation", "yes")
	}
	if (wire == "binary" || wire == "legacy-complete" || wire == "json-complete") && cursor == "" {
		req.Header.Set(lookupguard.WantCompleteHeader, "1")
	}
	if cursor != "" {
		req.Header.Set(lookupguard.CursorHeader, cursor)
	}
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	return res
}

func identityPoints(t *testing.T, wire string, res *httptest.ResponseRecorder) []string {
	t.Helper()
	require.Equal(t, http.StatusOK, res.Code, "%.200s", res.Body.Bytes())
	var points []string
	switch wire {
	case "legacy", "legacy-complete":
		var answer struct {
			Type    string
			Outputs []struct {
				Txid string
				Vout uint32
			}
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &answer))
		require.Equal(t, "output-list", answer.Type)
		for _, item := range answer.Outputs {
			points = append(points, fmt.Sprintf("%s.%d", item.Txid, item.Vout))
		}
	case "binary", "aggregate":
		require.Equal(t, "application/octet-stream", res.Header().Get("Content-Type"))
		r := util.NewReader(res.Body.Bytes())
		count, err := r.ReadVarInt()
		require.NoError(t, err)
		for range count {
			txid, err := r.ReadBytes(32)
			require.NoError(t, err)
			index, err := r.ReadVarInt()
			require.NoError(t, err)
			ctxLen, err := r.ReadVarInt()
			require.NoError(t, err)
			require.Zero(t, ctxLen)
			points = append(points, fmt.Sprintf("%s.%d", hex.EncodeToString(txid), index))
		}
	default:
		var answer lookup.LookupAnswer
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &answer))
		require.Equal(t, lookup.AnswerTypeOutputList, answer.Type)
		for _, item := range answer.Outputs {
			tx, err := transaction.NewTransactionFromBEEF(item.Beef)
			require.NoError(t, err)
			points = append(points, fmt.Sprintf("%s.%d", tx.TxID(), item.OutputIndex))
		}
	}
	return points
}

func assertIdentitySelectors(t *testing.T, mux http.Handler, subject, certifier string, live *transaction.Outpoint, hidden ...*transaction.Outpoint) {
	t.Helper()
	for _, wire := range []string{"json", "legacy"} {
		for _, q := range []topics.IdentityLookupQuery{
			{IdentityKey: subject}, {IdentityKey: subject, CertifierKey: certifier}, {CertifierKey: certifier},
			{Outpoint: live.String()},
		} {
			res := identityRequest(t, mux, wire, identityService, q, "", false)
			require.Equal(t, []string{live.String()}, identityPoints(t, wire, res), "%s %+v", wire, q)
		}
		for _, op := range hidden {
			res := identityRequest(t, mux, wire, identityService, topics.IdentityLookupQuery{Outpoint: op.String()}, "", false)
			require.Empty(t, identityPoints(t, wire, res), "%s %s", wire, op)
		}
	}
}

func TestIdentityServeSelectors(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	tx, subject, certifier := lookups.IdentityServeCertificate(t, 1)
	live := f.Admit(t, tx, false)
	var hidden []*transaction.Outpoint
	for _, seed := range []byte{2, 3, 4, 5, 6, 7} {
		tx, _, _ := lookups.IdentityServeCertificate(t, seed)
		hidden = append(hidden, f.Admit(t, tx, false))
	}
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), hidden[:1], topics.IdentityTopicName, &chainhash.Hash{4}))
	f.WithholdMark(t, hidden[1], "malformed")
	key := func(prefix string, op *transaction.Outpoint) []byte {
		return fmt.Appendf(nil, "%s%s:%d", prefix, op.Txid.String(), op.Index)
	}
	require.NoError(t, f.DB.Put(key("ovl3:tm_identity:", hidden[2]), []byte("corrupt"), nil))
	require.NoError(t, f.DB.Delete(key("lk_identity:v2:rid:", hidden[3]), nil))
	require.NoError(t, f.DB.Put(key("lk_identity:gone:", hidden[4]), []byte(`{"at":1}`), nil))
	ridKey := key("lk_identity:v2:rid:", hidden[5])
	id, err := f.DB.Get(ridKey, nil)
	require.NoError(t, err)
	require.NoError(t, f.DB.Delete(key("lk_identity:v2:rvo:"+string(id)+":", hidden[5]), nil))
	// Outpoint requires a readable item even when all storage evidence is good.
	tx, _, _ = lookups.IdentityServeCertificate(t, 8)
	badItem := f.Admit(t, tx, false)
	require.NoError(t, f.DB.Put(key("lk_identity:item:", badItem), []byte("corrupt"), nil))
	assertIdentitySelectors(t, identityRoutes(f), subject, certifier, live, append(hidden, badItem)...)
}

func TestIdentityServeWithheldReinsert(t *testing.T) {
	for _, withRows := range []bool{false, true} {
		t.Run(strconv.FormatBool(withRows), func(t *testing.T) {
			f := lookups.NewIdentityServeFixture(t)
			require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
			tx, subject, certifier := lookups.IdentityServeCertificate(t, 10)
			live := f.Admit(t, tx, false)
			tx, _, _ = lookups.IdentityServeCertificate(t, 11)
			hidden := f.Admit(t, tx, false)
			f.Withhold(t, hidden)
			f.LegacyRows(t, hidden, subject, certifier, withRows)
			assertIdentitySelectors(t, identityRoutes(f), subject, certifier, live, hidden)
		})
	}
}

func TestIdentityServeLargeRevelation(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	src, subject, _ := lookups.IdentityServeCertificate(t, 12)
	want := make([]string, 0, 300)
	var first *transaction.Outpoint
	for i := range 300 {
		op := f.Admit(t, lookups.IdentityServeCopy(t, src, uint64(i+1)), false)
		if i == 0 {
			first = op
		}
		want = append(want, op.String())
	}
	mux := identityRoutes(f)
	q := topics.IdentityLookupQuery{IdentityKey: subject}
	collect := func(wire string) []string {
		var points []string
		var cursor string
		for range 10 {
			res := identityRequest(t, mux, wire, identityService, q, cursor, false)
			points = append(points, identityPoints(t, wire, res)...)
			if res.Header().Get(lookupguard.TruncatedHeader) == "" {
				return points
			}
			next := res.Header().Get(lookupguard.CursorHeader)
			require.NotEmpty(t, next)
			require.NotEqual(t, cursor, next)
			cursor = next
		}
		t.Fatal("identity pages did not terminate")
		return nil
	}
	for _, wire := range []string{"json", "legacy", "aggregate"} {
		require.ElementsMatch(t, want, collect(wire), wire)
	}
	id, err := f.DB.Get([]byte("lk_identity:v2:rid:"+first.Txid.String()+":0"), nil)
	require.NoError(t, err)
	gone := append([]byte("lk_identity:v2:rgone:"), id...)
	_, err = f.DB.Get(gone, nil)
	require.Error(t, err)
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{first}, topics.IdentityTopicName, &chainhash.Hash{8}))
	_, err = f.DB.Get(gone, nil)
	require.NoError(t, err, "the storage spend publishes revocation before any identity callback")
	for _, wire := range []string{"json", "legacy", "aggregate"} {
		require.Empty(t, collect(wire), wire)
	}
}

func TestIdentityServeSkipBudget(t *testing.T) {
	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protected), func(t *testing.T) {
			f := lookups.NewIdentityServeFixture(t)
			require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
			tx, subject, _ := lookups.IdentityServeCertificate(t, 13)
			live := f.Admit(t, tx, false)
			src, _, _ := lookups.IdentityServeCertificate(t, 14)
			for i := range 300 {
				op := f.Admit(t, lookups.IdentityServeCopy(t, src, uint64(i+1)), protected)
				if !protected {
					f.WithholdMark(t, op, `{"code":"revelation_revoked"}`)
				}
			}
			mux := identityRoutes(f)
			query := topics.IdentityLookupQuery{IdentityKey: subject}
			for _, wire := range identityWires {
				first := identityRequest(t, mux, wire, identityService, query, "", true)
				if protected {
					require.Equal(t, []string{live.String()}, identityPoints(t, wire, first), wire)
					require.Empty(t, first.Header().Get(lookupguard.TruncatedHeader), wire)
					continue
				}
				require.Empty(t, identityPoints(t, wire, first), wire)
				require.Equal(t, "true", first.Header().Get(lookupguard.TruncatedHeader), wire)
				require.Equal(t, "256", first.Header().Get(lookupguard.CursorHeader), wire)
				next := identityRequest(t, mux, wire, identityService, query, "256", true)
				require.Equal(t, []string{live.String()}, identityPoints(t, wire, next), wire)
				require.Empty(t, next.Header().Get(lookupguard.TruncatedHeader), wire)
			}
			if protected {
				public := provenance.WithRequester(t.Context(), provenance.RequesterPublic)
				body, err := json.Marshal(query)
				require.NoError(t, err)
				answer, err := f.SelectIdentity(public, &lookup.LookupQuestion{Service: identityService, Query: body})
				require.NoError(t, err)
				require.Len(t, answer.Formulas, 1, "provenance is checked before hydration")
				unmarked := identityRequest(t, mux, "json", identityService, query, "", false)
				require.Len(t, identityPoints(t, "json", unmarked), 301)
			}
		})
	}
}

func TestIdentityServeLatchRoutes(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	tx, subject, _ := lookups.IdentityServeCertificate(t, 15)
	live := f.Admit(t, tx, false)
	mux := identityRoutes(f)
	q := topics.IdentityLookupQuery{IdentityKey: subject}
	for _, wire := range identityWires {
		res := identityRequest(t, mux, wire, identityService, q, "", false)
		require.Equal(t, http.StatusServiceUnavailable, res.Code, wire)
		require.Equal(t, "3", res.Header().Get("Retry-After"), wire)
		assertIdentityRouteError(t, wire, res, "lookup service temporarily unavailable")
	}
	for _, wire := range []string{"json", "legacy"} {
		res := identityRequest(t, mux, wire, topics.UHRPLookupServiceName, map[string]string{"content_hash": fmt.Sprintf("%064x", 1)}, "", false)
		require.Empty(t, identityPoints(t, wire, res))
	}
	require.NoError(t, f.Service.RunIdentityEvidencePass(t.Context()))
	for _, wire := range identityWires {
		res := identityRequest(t, mux, wire, identityService, q, "", false)
		require.Equal(t, []string{live.String()}, identityPoints(t, wire, res), wire)
	}
}

func assertIdentityRouteError(t *testing.T, wire string, res *httptest.ResponseRecorder, message string) {
	t.Helper()
	envelope := map[string]string{"status": "error", "message": message}
	if wire == "legacy" || wire == "legacy-complete" {
		envelope = map[string]string{"error": message}
	}
	body, err := json.Marshal(envelope)
	require.NoError(t, err)
	require.JSONEq(t, string(body), res.Body.String(), wire)
}

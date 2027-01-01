package lookups_test

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

var queryWires = []string{"json", "legacy"}
var queryKeys = strings.NewReplacer(
	"K", "02"+strings.Repeat("1", 64), "J", "02"+strings.Repeat("2", 64),
	"C", "03"+strings.Repeat("3", 64), "D", "03"+strings.Repeat("4", 64),
	"M", "02"+strings.Repeat("5", 64), "N", "02"+strings.Repeat("6", 64),
)

type identityQueryFixture struct {
	lookups.IdentityServeFixture
	mux    http.Handler
	points []string
}

func newIdentityQueryFixture(t *testing.T, bulk int) identityQueryFixture {
	t.Helper()
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	batch := new(leveldb.Batch)
	add := func(i, at int, subject, certifier, class, serial string, spent bool) string {
		tx := transaction.NewTransaction()
		tx.LockTime = uint32(i)
		lock := script.Script{script.OpTRUE}
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1})
		hash := tx.TxID().String()
		beef, err := transaction.NewBeefFromTransaction(tx)
		require.NoError(t, err)
		body, err := storage.StorableBEEFBytes(beef, tx.TxID())
		require.NoError(t, err)
		suffix := hash + ":0"
		subject, certifier = queryKeys.Replace(subject), queryKeys.Replace(certifier)
		fields := map[string]string{}
		if i <= 2 {
			fields["bio"] = "x"
		}
		item, err := json.Marshal(map[string]any{
			"v": 2, "rules": 1, "tiebreak": suffix, "identity_key": subject, "certifier_key": certifier,
			"cert_type": class, "serial_number": serial, "revocation_outpoint": hash + ".1",
			"fields": fields, "fields_omitted": []string{}, "admitted_at": at,
		})
		require.NoError(t, err)
		primary := fmt.Appendf(nil, `{"txid":%q,"index":0,"topic":"tm_identity","score":1,"bytes":%d,"spent":%t}`, hash, len(body), spent)
		batch.Put([]byte("ovl3:tm_identity:"+suffix), primary)
		batch.Put([]byte("txi3:"+hash+":tm_identity:0"), nil)
		batch.Put([]byte("beef3:"+hash), body)
		batch.Put([]byte("lk_identity:item:"+suffix), item)
		// v3.10.3 reads the v1 selectors and the common fields of the item.
		batch.Put([]byte("lk_identity:key:"+subject+":"+suffix), nil)
		batch.Put([]byte("lk_identity:crt:"+certifier+":"+suffix), nil)
		order := fmt.Sprintf("%016x:%s", math.MaxInt64-int64(at), suffix)
		batch.Put([]byte("lk_identity:v2:sub:"+subject+":"+order), nil)
		batch.Put([]byte("lk_identity:v2:crt:"+certifier+":"+order), nil)
		batch.Put([]byte("lk_identity:v2:ord:"+order), nil)
		batch.Put(fmt.Appendf(nil, "lk_identity:v2:ser:%x:%s", sha256.Sum256([]byte(serial)), order), nil)
		batch.Put([]byte("lk_identity:v2:rid:"+suffix), []byte(hash))
		batch.Put([]byte("lk_identity:v2:rvo:"+hash+":"+suffix), nil)
		return hash + ".0"
	}
	p := add(1, 3, "K", "C", "T", "S", false)
	q := add(2, 4, "K", "D", "U", "R", false)
	o := add(3, 2, "J", "C", "T", "W", false)
	spent := add(4, 1, "N", "D", "U", "Z", true)
	points := []string{p, q, o, spent}
	for i := range bulk {
		points = append(points, add(i+5, 1, "M", "D", "T", "B", false))
		if batch.Len() >= 10_000 {
			require.NoError(t, f.DB.Write(batch, nil))
			batch.Reset()
		}
	}
	require.NoError(t, f.DB.Write(batch, nil))
	slices.Sort(points[4:])
	return identityQueryFixture{f, identityRoutes(f), points}
}

func (f identityQueryFixture) request(t *testing.T, wire, query, cursor string) *httptest.ResponseRecorder {
	t.Helper()
	query = strings.NewReplacer(
		`"K"`, strconv.Quote(queryKeys.Replace("K")), `"J"`, strconv.Quote(queryKeys.Replace("J")),
		`"C"`, strconv.Quote(queryKeys.Replace("C")), `"D"`, strconv.Quote(queryKeys.Replace("D")),
		`"M"`, strconv.Quote(queryKeys.Replace("M")), `"N"`, strconv.Quote(queryKeys.Replace("N")),
		`"O"`, strconv.Quote(f.points[2]),
	).Replace(query)
	if query != "" {
		return identityRequest(t, f.mux, wire, identityService, json.RawMessage(query), cursor, false)
	}
	path := "/lookup"
	if wire == "legacy" {
		path = "/overlay/query"
	}
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"service":"ls_identity"}`)).WithContext(t.Context())
	f.mux.ServeHTTP(res, req)
	return res
}

var identityQueryLegacyRows = []struct{ name, query string }{
	{"subject", `{"identityKey":"K"}`},
	{"subject-alias", `{"identityKey":"K","certifierKey":"C"}`},
	{"alias", `{"certifierKey":"C"}`},
	{"outpoint", `{"outpoint":"O"}`},
	{"alias-outpoint", `{"certifierKey":"C","outpoint":"O"}`},
	{"subject-outpoint", `{"identityKey":"K","outpoint":"O"}`},
	{"null-subject-alias", `{"identityKey":null,"certifierKey":"C"}`},
	{"serial", `{"identityKey":"K","serialNumber":"S"}`},
	{"certifiers", `{"identityKey":"K","certifiers":["C"]}`},
	{"types", `{"identityKey":"K","certificateTypes":["T"]}`},
	{"limit", `{"identityKey":"K","limit":1}`},
	{"offset", `{"identityKey":"K","offset":1}`},
	{"case", `{"IdentityKey":"K"}`},
	{"missing-query", ""},
	{"null-query", "null"},
	{"empty-attributes", `{"attributes":{}}`},
	{"empty-attributes-with-subject", `{"attributes":{},"identityKey":"K"}`},
	{"null-attributes-with-alias", `{"attributes":null,"certifierKey":"C"}`},
	{"duplicate-attributes", `{"attributes":{"bio":"x"},"attributes":{}}`},
	{"empty-subject-outpoint", `{"identityKey":"","outpoint":"O"}`},
	{"null-subject-outpoint", `{"identityKey":null,"outpoint":"O"}`},
	{"subject-empty-alias", `{"identityKey":"K","certifierKey":""}`},
	{"empty-alias-outpoint", `{"certifierKey":"","outpoint":"O"}`},
	{"subject-bad-outpoint", `{"identityKey":"K","outpoint":7}`},
	{"bad-outpoint", `{"outpoint":7}`},
	{"bad-subject", `{"identityKey":7,"outpoint":"O"}`},
	{"bad-alias", `{"certifierKey":7,"outpoint":"O"}`},
	{"bad-attributes", `{"attributes":7}`},
	{"alias-string-limit", `{"certifierKey":"C","limit":"2"}`},
	{"outpoint-empty-certifiers", `{"outpoint":"O","certifiers":[]}`},
	{"subject-exact-null", `{"identityKey":"K","exactVersion":null}`},
	{"no-match", `{"identityKey":"02ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"}`},
	{"over-count", `{"identityKey":"M"}`},
	{"spent", `{"identityKey":"N"}`},
	{"attributes-alone", `{"attributes":{"bio":"x"}}`},
	{"attributes-subject", `{"attributes":{"bio":"x"},"identityKey":"K"}`},
	{"attributes-alias", `{"attributes":{"bio":"x"},"certifierKey":"C"}`},
	{"attributes-outpoint", `{"attributes":{"bio":"x"},"outpoint":"O"}`},
	{"attributes-subject-alias", `{"attributes":{"bio":"x"},"identityKey":"K","certifierKey":"C"}`},
	{"attributes-subject-outpoint", `{"attributes":{"bio":"x"},"identityKey":"K","outpoint":"O"}`},
	{"attributes-alias-outpoint", `{"attributes":{"bio":"x"},"certifierKey":"C","outpoint":"O"}`},
	{"attributes-empty-alias", `{"attributes":{},"certifierKey":"C"}`},
	{"attributes-empty-outpoint", `{"attributes":{},"outpoint":"O"}`},
	{"attributes-empty-old-selectors", `{"attributes":{},"identityKey":"K","certifierKey":"C","outpoint":"O"}`},
	{"attributes-empty-outpoint-value", `{"outpoint":"","attributes":{"bio":"x"}}`},
	{"attributes-null-value", `{"attributes":{"bio":null}}`},
}

func TestIdentityQueryLegacyMatrix(t *testing.T) {
	f := newIdentityQueryFixture(t, 15_000)
	assertIdentityQueryLegacyMatrix(t, f, false)
}

// The historical replay supplies the same fixture under the v3.10.3
// handlers and enables assertions against that version's column.
func assertIdentityQueryLegacyMatrix(t *testing.T, f identityQueryFixture, historical bool) {
	t.Helper()
	column := 2
	if historical {
		column = 1
	}
	file, err := os.Open("testdata/identity_query_legacy_matrix.txt")
	require.NoError(t, err)
	defer file.Close()
	lines := bufio.NewScanner(file)
	for _, row := range identityQueryLegacyRows {
		for _, wire := range queryWires {
			res := f.request(t, wire, row.query, "")
			got := fmt.Sprintf("%d %x", res.Code, sha256.Sum256(res.Body.Bytes()))
			require.True(t, lines.Scan(), "%s %s", row.name, wire)
			fields := strings.Split(lines.Text(), " | ")
			require.Len(t, fields, 3)
			require.Equal(t, row.name+" "+wire, fields[0])
			require.Equal(t, fields[column], got, "%s %s", row.name, wire)
			if !historical && row.name == "over-count" {
				require.Equal(t, "10000", res.Header().Get(lookupguard.CursorHeader), wire)
				require.Equal(t, "true", res.Header().Get(lookupguard.TruncatedHeader), wire)
			}
		}
	}
	require.False(t, lines.Scan())
	require.NoError(t, lines.Err())
}

func TestIdentityQueryWitnesses(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	p, q, o := f.points[0], f.points[1], f.points[2]
	for _, tc := range []struct {
		query string
		want  []string
		code  string
	}{
		{`{"serialNumber":"S","limit":0,"offset":-1}`, []string{p}, ""},
		{`{"serialNumber":"S","offset":2147483649}`, nil, ""},
		{`{"attributes":{},"certifiers":null}`, nil, ""},
		{`{"identityKey":"K","certificateTypes":[],"certifiers":null}`, nil, ""},
		{`{"attributes":{"any":"a"},"certifiers":null}`, nil, "lookup failed"},
		{`{"attributes":{"any":"a","inactive":7}}`, nil, "lookup failed"},
		{`{"attributes":{"any":"a"},"limit":0.5}`, nil, ""},
		{`{"attributes":{"bio":"x"}}`, []string{q, p}, ""},
		{`{"attributes":{"bio":null}}`, nil, "lookup failed"},
		{`{"attributes":{"bio":"\uFEFF\u2028"}}`, nil, ""},
		{`{"attributes":{"any":"💡"}}`, nil, ""},
		{`{"serialNumber":"S","attributes":7,"identityKey":7,"certifiers":7,"certifierKey":7,"outpoint":7}`, []string{p}, ""},
		{`{"serialNumber":"S","identityKey":"K","certificateTypes":["U"]}`, []string{p}, ""},
		{`{"serialNumber":7,"identityKey":"K"}`, nil, "lookup failed"},
		{`{"serialNumber":null,"outpoint":"O","limit":0.5}`, nil, ""},
		{`{"serialNumber":"","offset":0.5}`, nil, ""},
		{`{"serialNumber":"S","serialNumber":"R"}`, []string{q}, ""},
		{`{"attributes":{},"identityKey":"K","certificateTypes":["T"],"outpoint":"O"}`, nil, ""},
		{`{"identityKey":"K","certificateTypes":["T"],"certifiers":["D"],"outpoint":"O"}`, nil, ""},
		{`{"identityKey":"K","certificateTypes":null,"outpoint":"O"}`, nil, "lookup failed"},
		{`{"identityKey":"K","certificateTypes":[null]}`, nil, "lookup failed"},
		{`{"identityKey":"K","certifiers":null}`, nil, "lookup failed"},
		{`{"identityKey":null,"certifiers":null}`, nil, "lookup failed"},
		{`{"identityKey":"broken","certifiers":[]}`, nil, ""},
		{`{"identityKey":"K","certifierKey":null,"certifiers":[]}`, []string{q, p}, ""},
		{`{"identityKey":"K","certifiers":["D"],"certifierKey":"C"}`, []string{q, p}, ""},
		{`{"certifiers":["D","C","D"],"certifierKey":"C","outpoint":"O"}`, []string{q, p, o}, ""},
		{`{"certificateTypes":7,"certifiers":["C"]}`, []string{p, o}, ""},
		{`{"certifiers":null}`, nil, "lookup failed"},
		{`{"certifiers":null,"outpoint":"O"}`, nil, "lookup failed"},
		{`{"certifiers":[null],"outpoint":"O"}`, nil, "lookup failed"},
		{`{"certifiers":[],"offset":0.5}`, nil, ""},
		{`{"certifierKey":null,"outpoint":"O","offset":1}`, nil, ""},
		{`{"outpoint":"O","limit":1}`, []string{o}, ""},
		{`{"outpoint":"","certifierKey":null}`, nil, "lookup failed"},
		{`{"outpoint":null}`, nil, "lookup failed"},
		{`{"identityKey":"K","limit":0.5}`, nil, "lookup failed"},
		{`{"identityKey":"K","offset":0.5}`, nil, "lookup failed"},
		{`{"identityKey":"K","offset":9007199254740992}`, nil, "lookup failed"},
		{`{"identityKey":"K","limit":9007199254740992}`, nil, "lookup failed"},
		{`{"identityKey":"K","limit":9007199254740991,"offset":-0.5}`, []string{q, p}, ""},
		{`{"identityKey":"K","limit":-0.5,"offset":9007199254740991}`, nil, ""},
		{`{"identityKey":"K","limit":null,"offset":"1"}`, []string{q, p}, ""},
		{`{"identityKey":"K","limit":1,"offset":1}`, []string{p}, ""},
		{`{}`, nil, "lookup failed"},
	} {
		for _, wire := range queryWires {
			res := f.request(t, wire, tc.query, "")
			if tc.code == "" {
				require.Equal(t, tc.want, identityPoints(t, wire, res), "%s %s", wire, tc.query)
				require.Empty(t, res.Header().Get(lookupguard.TruncatedHeader), tc.query)
			} else {
				require.Equal(t, http.StatusBadRequest, res.Code, "%s %s", wire, tc.query)
				require.Contains(t, res.Body.String(), strconv.Quote(tc.code), tc.query)
			}
		}
	}
	for _, over := range []string{
		`{"attributes":{"` + strings.Repeat("n", 51) + `":"x"}}`,
		`{"attributes":{"n":"` + strings.Repeat("é", 257) + `"}}`,
		`{"attributes":{"":"x"}}`,
		`{"certifiers":[` + strings.Repeat(`"C",`, 32) + `"D"]}`,
		`{"identityKey":"K","certificateTypes":[` + strings.Repeat(`"T",`, 32) + `"U"]}`,
	} {
		for _, wire := range queryWires {
			res := f.request(t, wire, over, "")
			require.Equal(t, http.StatusBadRequest, res.Code, over)
			require.Contains(t, res.Body.String(), `"lookup failed"`, over)
		}
	}

	for _, value := range []string{"null", "1", "{}", "false", `"1"`, `1,"exactVersion":null`} {
		for _, wire := range []string{"json", "legacy", "json-complete", "legacy-complete"} {
			res := f.request(t, wire, `{"serialNumber":7,"attributes":7,"exactVersion":`+value+"}", "")
			require.Equal(t, http.StatusBadRequest, res.Code, wire)
			require.Contains(t, res.Body.String(), `"code":"bad_exact_query"`, wire)
		}
	}
}

func TestIdentityQueryCountWindowAndPositions(t *testing.T) {
	f := newIdentityQueryFixture(t, 15_000)
	for _, wire := range queryWires {
		query := `{"identityKey":"M","limit":20000}`
		first := f.request(t, wire, query, "")
		require.Equal(t, f.points[4:10004], identityPoints(t, wire, first))
		require.Equal(t, "true", first.Header().Get(lookupguard.TruncatedHeader))
		next := first.Header().Get(lookupguard.CursorHeader)
		require.Equal(t, "10000", next)
		second := f.request(t, wire, query, next)
		require.Equal(t, f.points[10004:], identityPoints(t, wire, second))
		require.Empty(t, second.Header().Get(lookupguard.TruncatedHeader))
	}
	_, eng := pageRoutes(f.Store, map[string]engine.LookupService{identityService: f.Service}, nil)
	query := fmt.Appendf(nil, `{"identityKey":%q,"offset":1}`, queryKeys.Replace("M"))
	res, err := lookupguard.Lookup(t.Context(), eng, &lookup.LookupQuestion{Service: identityService, Query: query}, 4)
	require.NoError(t, err)
	require.Len(t, res.Positions, 10000)
	require.Len(t, res.Answer.Outputs, len(res.Positions))
	for i, position := range res.Positions {
		require.Equal(t, 4+i, position.Cursor)
		item := res.Answer.Outputs[i]
		tx, err := transaction.NewTransactionFromBEEF(item.Beef)
		require.NoError(t, err)
		require.Equal(t, f.points[4+1+position.Cursor], fmt.Sprintf("%s.%d", tx.TxID(), item.OutputIndex))
	}
}

func TestIdentityQueryExaminationAndScanError(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	prefix := "lk_identity:v2:sub:" + queryKeys.Replace("K") + ":"
	batch := new(leveldb.Batch)
	// Two valid rows plus 49,998 malformed index rows exhaust the budget
	// exactly. Malformed rows count even when they cannot identify an item.
	for i := range 49_998 {
		batch.Put(fmt.Appendf(nil, "%sZ%05d", prefix, i), nil)
	}
	require.NoError(t, f.DB.Write(batch, nil))
	query := `{"identityKey":"K","offset":2}`
	for _, wire := range queryWires {
		res := f.request(t, wire, query, "")
		require.Empty(t, identityPoints(t, wire, res))
		require.Empty(t, res.Header().Get(lookupguard.TruncatedHeader))
	}
	require.NoError(t, f.DB.Put([]byte(prefix+"ZZ"), nil, nil))
	for _, wire := range []string{"json", "legacy", "json-complete", "legacy-complete"} {
		res := f.request(t, wire, query, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"code":"query_too_broad"`)
	}
	f.FailSnapshotScan(t, 1)
	for _, wire := range queryWires {
		res := f.request(t, wire, `{"identityKey":"K"}`, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"lookup failed"`)
	}
}

func TestIdentityQuerySDKRevocationSerial(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, _, _ := lookups.IdentityServeCertificate(t, 93)
	point := f.Admit(t, tx, false)
	checked, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
	require.Equal(t, topics.Admit, verdict.Kind)
	// Exact query sent by ts-sdk IdentityClient.ts:198-210
	// (revokeCertificateRevelation).
	query := json.RawMessage(fmt.Sprintf(`{"serialNumber":%q}`, checked.SerialNumber))
	for _, wire := range queryWires {
		res := identityRequest(t, identityRoutes(f), wire, identityService, query, "", false)
		require.Equal(t, []string{point.String()}, identityPoints(t, wire, res))
	}
}

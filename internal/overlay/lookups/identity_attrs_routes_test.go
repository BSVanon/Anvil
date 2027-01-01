package lookups_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"
)

func setIdentityFixtureFields(t *testing.T, f lookups.IdentityServeFixture, point string,
	fields, omitted map[string]string, truncated bool) {
	t.Helper()
	suffix := strings.Replace(point, ".", ":", 1)
	key := []byte("lk_identity:item:" + suffix)
	body, err := f.DB.Get(key, nil)
	require.NoError(t, err)
	var item map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&item))
	admittedAt, err := item["admitted_at"].(json.Number).Int64()
	require.NoError(t, err)
	names := make([]string, 0, len(omitted))
	batch := new(leveldb.Batch)
	order := fmt.Sprintf("%016x:%s", math.MaxInt64-admittedAt, suffix)
	for name, value := range omitted {
		names = append(names, name)
		batch.Put(identityFixtureSideKey(point, name), []byte(value))
		batch.Put(identityFixtureAttributeKey(name, value, order), nil)
	}
	for name, value := range fields {
		batch.Put(identityFixtureAttributeKey(name, value, order), nil)
	}
	slices.Sort(names)
	item["fields"], item["fields_omitted"] = fields, names
	if truncated {
		item["fields_omitted_truncated"] = true
	}
	body, err = json.Marshal(item)
	require.NoError(t, err)
	batch.Put(key, body)
	require.NoError(t, f.DB.Write(batch, nil))
}

func identityFixtureAttributeKey(name, value, order string) []byte {
	return fmt.Appendf(nil, "lk_identity:v2:att:%x:%s", sha256.Sum256([]byte(name+"\x00"+value)), order)
}

func identityFixtureSideKey(point, name string) []byte {
	return fmt.Appendf(nil, "lk_identity:v2:big:%x:%s", sha256.Sum256([]byte(name)), strings.Replace(point, ".", ":", 1))
}

func TestIdentityAttributeMatching(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	alice, bob, padded := f.points[0], f.points[1], f.points[2]
	for i, fields := range []map[string]string{
		{"userName": "Alice Smith", "handle": "alice", "bio": "bar K٣ 💡 a.b", "profilePhoto": "photohidden"},
		{"userName": "alice smith", "handle": "malice", "bio": "foo bar axb", "icon": "iconhidden"},
		{"userName": "Alice  Smith", "handle": "unrelated", "bio": "A\u0085B A\u2028B"},
	} {
		setIdentityFixtureFields(t, f.IdentityServeFixture, f.points[i], fields, nil, false)
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{`{"attributes":{"userName":"  Alice   Smith "}}`, []string{alice}},
		{`{"attributes":{"userName":"\ufeff\tAlice\u00a0\u2009Smith\u2029"}}`, []string{alice}},
		{`{"attributes":{"userName":"alice smith"}}`, []string{bob}},
		{`{"attributes":{"userName":"Alice\u0085Smith"}}`, nil},
		{`{"attributes":{"handle":"ali"}}`, []string{bob, alice}},
		{`{"attributes":{"handle":"ALI"}}`, []string{bob, alice}},
		{`{"attributes":{"bio":"a.b"}}`, []string{alice}},
		{`{"attributes":{"handle":"ali","bio":" BAR\u3000a.b "}}`, []string{alice}},
		{`{"attributes":{"handle":"ali","userName":" \ufeff "}}`, []string{bob, alice}},
		{`{"attributes":{"bio":"a\u0085b"}}`, []string{padded}},
		{`{"attributes":{"bio":"a\u2028b"}}`, []string{bob, alice, padded}},
		{`{"attributes":{"any":" "}}`, nil},
		{`{"attributes":{"any":"a","userName":"Alice Smith"}}`, nil},
		{`{"attributes":{"any":"al","userName":"Bob"}}`, []string{bob, alice, padded}},
		{`{"attributes":{"any":"💡"}}`, []string{alice}},
		{`{"attributes":{"any":"a💡"}}`, []string{alice, padded}},
		{`{"attributes":{"any":"alice"}}`, []string{bob, alice, padded}},
		{`{"attributes":{"any":"foo-bar"},"certifierKey":"C"}`, []string{alice}},
		{`{"attributes":{"any":"foobar"}}`, nil},
		{`{"attributes":{"any":"*--"}}`, nil},
		{`{"attributes":{"any":"x-k٣"}}`, []string{alice}},
		{`{"attributes":{"bio":"k٣"}}`, []string{alice}},
		{`{"attributes":{"any":"x-k٣z"}}`, nil},
		{`{"attributes":{"any":"photohidden iconhidden"}}`, nil},
		{`{"attributes":{"any":"ph"}}`, nil},
		{`{"attributes":{"any":"nh"}}`, nil},
		{`{"attributes":{"handle":"ali"},"certifiers":[]}`, []string{bob, alice}},
		{`{"attributes":{"handle":"ali"},"certifiers":["D","C","D"],"certifierKey":"C","limit":1,"offset":1}`, []string{alice}},
		{`{"attributes":{"userName":"Alice Smith"},"certifiers":["D"]}`, nil},
		{`{"attributes":{"handle":"ali"},"certifiers":["invalid"]}`, nil},
		{`{"attributes":{"handle":"ali"},"identityKey":7,"certificateTypes":7,"outpoint":7}`, []string{bob, alice}},
		{`{"attributes":{"handle":"ali","handle":"unrelated"}}`, []string{padded}},
		{`{"attributes":{"handle":"ali"},"certifierKey":null,"limit":"1","offset":null}`, []string{bob, alice}},
	} {
		for _, wire := range queryWires {
			require.Equal(t, tc.want, identityPoints(t, wire, f.request(t, wire, tc.query, "")), "%s %s", wire, tc.query)
		}
	}
	for _, query := range []string{
		`{"attributes":{"handle":"ali"},"certifierKey":7}`,
		`{"attributes":{"handle":"ali"},"certifiers":null}`,
		`{"attributes":{"handle":"ali"},"limit":0.5}`,
		`{"attributes":{"any":"---"},"limit":0.5}`,
		`{"attributes":{"handle":"ali"},"offset":9007199254740992}`,
		`{"attributes":{"any":"al","inactive":"` + strings.Repeat("z", 513) + `"}}`,
		`{"attributes":{"any":"al","inactive":null}}`,
		`{"attributes":{"any":"al",` + strings.Join(excessIdentityAttributes(), ",") + `}}`,
	} {
		for _, wire := range queryWires {
			res := f.request(t, wire, query, "")
			require.Equal(t, http.StatusBadRequest, res.Code, query)
			require.Contains(t, res.Body.String(), `"lookup failed"`, query)
		}
	}
}

func excessIdentityAttributes() []string {
	values := make([]string, 16)
	for i := range values {
		values[i] = fmt.Sprintf(`"field%d":"x"`, i)
	}
	return values
}

func TestIdentityAttributeScanSources(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	alice, bob := f.points[0], f.points[1]
	setIdentityFixtureFields(t, f.IdentityServeFixture, alice, map[string]string{"userName": "Alice", "handle": "match"}, nil, false)
	setIdentityFixtureFields(t, f.IdentityServeFixture, bob, map[string]string{"userName": "Alice ", "handle": "match"}, nil, false)
	// A stale exact-index row still has to pass raw field equality.
	order := fmt.Sprintf("%016x:%s", int64(math.MaxInt64-4), strings.Replace(bob, ".", ":", 1))
	require.NoError(t, f.DB.Put(identityFixtureAttributeKey("userName", "Alice", order), nil, nil))
	var scans []string
	f.ObserveSnapshotScans(t, func(prefix string) { scans = append(scans, prefix) })
	batch := new(leveldb.Batch)
	for i := range 50_001 {
		batch.Put(fmt.Appendf(nil, "lk_identity:v2:ord:Z%05d", i), nil)
	}
	require.NoError(t, f.DB.Write(batch, nil))
	for _, wire := range queryWires {
		scans = nil
		res := f.request(t, wire, `{"attributes":{"handle":"match","userName":" Alice "},"certifiers":["C","D"]}`, "")
		require.Equal(t, []string{alice}, identityPoints(t, wire, res))
		require.Equal(t, []string{string(identityFixtureAttributeKey("userName", "Alice", ""))}, scans)

		scans = nil
		res = f.request(t, wire, `{"attributes":{"handle":"match"},"certifiers":["C","D","C"]}`, "")
		require.Equal(t, []string{bob, alice}, identityPoints(t, wire, res))
		require.Equal(t, []string{"lk_identity:v2:crt:" + queryKeys.Replace("C") + ":", "lk_identity:v2:crt:" + queryKeys.Replace("D") + ":"}, scans)

		scans = nil
		res = f.request(t, wire, `{"attributes":{"handle":"match"},"offset":2}`, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"code":"query_too_broad"`)
		require.Equal(t, []string{"lk_identity:v2:ord:"}, scans)
	}
}

func TestIdentityAttributeOmittedFields(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	point := f.points[0]
	bio := strings.Repeat("x", 5<<10) + " tailprobe"
	name := strings.Repeat("y", 4097)
	setIdentityFixtureFields(t, f.IdentityServeFixture, point, map[string]string{}, map[string]string{
		"bio": bio, "userName": name, "photo": "",
	}, false)
	for _, wire := range queryWires {
		for _, query := range []string{`{"attributes":{"bio":"tailprobe"}}`, `{"attributes":{"any":"tailprobe"}}`} {
			require.Equal(t, []string{point}, identityPoints(t, wire, f.request(t, wire, query, "")))
		}
		require.Empty(t, identityPoints(t, wire, f.request(t, wire, `{"attributes":{"userName":`+strconv.Quote(name[:512])+`}}`, "")))
		res := f.request(t, wire, `{"attributes":{"userName":`+strconv.Quote(name)+`}}`, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"lookup failed"`)
		for _, query := range []string{`{"identityKey":"K"}`, `{"certifierKey":"C"}`, `{"serialNumber":"S"}`} {
			require.Contains(t, identityPoints(t, wire, f.request(t, wire, query, "")), point)
		}
	}
	side := identityFixtureSideKey(point, "bio")
	f.ObserveSnapshots(t, func() { require.NoError(t, f.DB.Delete(side, nil)) })
	for _, wire := range queryWires {
		require.NoError(t, f.DB.Put(side, []byte(bio), nil))
		require.Equal(t, []string{point}, identityPoints(t, wire, f.request(t, wire, `{"attributes":{"bio":"tailprobe"}}`, "")))
		res := f.request(t, wire, `{"attributes":{"any":"tailprobe"}}`, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"lookup failed"`)
	}
}

func TestIdentityAttributeTruncatedFields(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	mux := identityRoutes(f)
	var points []string
	for i := range 9 {
		tx, _, _ := lookups.IdentityServeCertificate(t, byte(95+i))
		point := f.Admit(t, tx, false).String()
		// Simulate the persisted truncation flag. The omitted handle is only
		// available from the genuine certificate in the stored transaction.
		setIdentityFixtureFields(t, f, point, map[string]string{}, map[string]string{"domain": "EXAMPLE.TEST"}, true)
		points = append([]string{point}, points...)
		for _, wire := range queryWires {
			for _, query := range []json.RawMessage{
				json.RawMessage(`{"attributes":{"handle":"Ex-Ample"}}`),
				json.RawMessage(`{"attributes":{"any":"ample"}}`),
			} {
				res := identityRequest(t, mux, wire, identityService, query, "", false)
				if i < 8 {
					require.Equal(t, points, identityPoints(t, wire, res))
				} else {
					require.Equal(t, http.StatusBadRequest, res.Code)
					require.Contains(t, res.Body.String(), `"code":"query_too_broad"`)
				}
			}
		}
	}
	require.NoError(t, f.DB.Delete(identityFixtureSideKey(points[0], "domain"), nil))
	for _, wire := range queryWires {
		res := identityRequest(t, mux, wire, identityService, json.RawMessage(`{"attributes":{"any":"ample"}}`), "", false)
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"lookup failed"`)
	}
}

func TestIdentityAttributeVisibility(t *testing.T) {
	f := newIdentityQueryFixture(t, 0)
	match, spent, withheld := f.points[2], f.points[0], f.points[1]
	for i := range 3 {
		setIdentityFixtureFields(t, f.IdentityServeFixture, f.points[i], map[string]string{"userName": "Sample"}, nil, false)
	}
	withheldPoint, err := transaction.OutpointFromString(withheld)
	require.NoError(t, err)
	f.WithholdMark(t, withheldPoint, `{"code":"revelation_revoked"}`)
	spentPoint, err := transaction.OutpointFromString(spent)
	require.NoError(t, err)
	require.NoError(t, f.Store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{spentPoint}, topics.IdentityTopicName, &chainhash.Hash{4}))
	const query = `{"attributes":{"userName":"Sample"},"limit":1}`
	for _, wire := range queryWires {
		require.Equal(t, []string{match}, identityPoints(t, wire, f.request(t, wire, query, "")))
	}
	f.FailSnapshotRead(t, "lk_identity:item:"+strings.Replace(match, ".", ":", 1))
	for _, wire := range queryWires {
		res := f.request(t, wire, query, "")
		require.Equal(t, http.StatusBadRequest, res.Code)
		require.Contains(t, res.Body.String(), `"lookup failed"`)
	}
}

func TestIdentityAttributeToolboxDiscovery(t *testing.T) {
	f := lookups.NewIdentityServeFixture(t)
	f.BootLookup(t)
	tx, _, certifier := lookups.IdentityServeCertificate(t, 123)
	tx.MerklePath = transaction.NewMerklePath(700_000, [][]*transaction.PathElement{
		{{Hash: tx.TxID(), Txid: new(true)}},
	})
	point := f.Admit(t, tx, false)
	mux := identityRoutes(f)
	// wallet-toolbox Wallet.ts (discoverByAttributes) passes this query to
	// identityUtils.ts (queryOverlay and parseResults).
	query := json.RawMessage(fmt.Sprintf(`{"attributes":{"handle":"Ex-Ample"},"certifiers":[%q]}`, certifier))
	for _, wire := range queryWires {
		res := identityRequest(t, mux, wire, identityService, query, "", false)
		require.Equal(t, []string{point.String()}, identityPoints(t, wire, res))
		if wire == "json" {
			var answer lookup.LookupAnswer
			require.NoError(t, json.Unmarshal(res.Body.Bytes(), &answer))
			output := answer.Outputs[0]
			got, err := transaction.NewTransactionFromBEEF(output.Beef)
			require.NoError(t, err)
			require.Equal(t, tx.MerklePath.Bytes(), got.MerklePath.Bytes())
			expected, verdict := topics.CheckIdentityOutput(t.Context(), tx, 0)
			require.Equal(t, topics.Admit, verdict.Kind)
			checked, verdict := topics.CheckIdentityOutput(t.Context(), got, output.OutputIndex)
			require.Equal(t, topics.Admit, verdict.Kind)
			require.Equal(t, expected.SerialNumber, checked.SerialNumber)
			require.Equal(t, "Ex-Ample", checked.Revealed["handle"])
		}
	}
}

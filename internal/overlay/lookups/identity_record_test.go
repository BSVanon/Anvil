package lookups

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func identityRecordFixture() identityRecordV2 {
	return identityRecordV2{
		IdentityKey:        "02" + strings.Repeat("ab", 32),
		CertifierKey:       "03" + strings.Repeat("cd", 32),
		CertType:           "dHlwZQ==",
		SerialNumber:       "c2VyaWFs",
		RevocationOutpoint: strings.Repeat("a", 64) + ".1",
		Fields:             map[string]string{"z": "<>&", "a": "first"},
		AdmittedAt:         123,
		Tiebreak:           strings.Repeat("b", 64) + ":2",
	}
}

func TestIdentityRecordCodec(t *testing.T) {
	rec := identityRecordFixture()
	body, omitted, err := encodeIdentityRecord(rec)
	if err != nil || len(omitted) != 0 {
		t.Fatalf("encode omitted %v with error %v", omitted, err)
	}
	want := `{"v":2,"rules":1,"identity_key":"` + rec.IdentityKey +
		`","certifier_key":"` + rec.CertifierKey + `","cert_type":"dHlwZQ==","serial_number":"c2VyaWFs",` +
		`"revocation_outpoint":"` + rec.RevocationOutpoint + `","fields":{"a":"first","z":"<>&"},` +
		`"fields_omitted":[],"admitted_at":123,"tiebreak":"` + rec.Tiebreak + `"}`
	if string(body) != want {
		t.Fatalf("encoded = %s\nwant      %s", body, want)
	}
	rec.V, rec.Rules, rec.FieldsOmitted = 2, 1, []string{}
	got := decodeIdentityRecord(body, rec.Tiebreak)
	if got.kind != identityRecordV2Kind || !reflect.DeepEqual(got.v2, &rec) {
		t.Fatalf("v2 read: kind %d, record %+v", got.kind, got.v2)
	}

	legacy := identityRecord{rec.IdentityKey, rec.CertifierKey, rec.CertType, rec.SerialNumber, rec.AdmittedAt}
	var rollback identityRecord
	if err := json.Unmarshal(body, &rollback); err != nil || rollback != legacy {
		t.Fatalf("legacy struct read of v2 = %+v, %v", rollback, err)
	}
	v1, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	got = decodeIdentityRecord(v1, rec.Tiebreak)
	if got.kind != identityRecordV1Kind || got.v1 == nil || *got.v1 != legacy {
		t.Fatalf("v1 read: kind %d, record %+v", got.kind, got.v1)
	}
	withUnknown := append([]byte(`{"future":{"data":null},`), body[1:]...)
	if got := decodeIdentityRecord(withUnknown, rec.Tiebreak); got.kind != identityRecordV2Kind {
		t.Fatal("unknown member prevented v2 read")
	}
}

func TestIdentityRecordUnreadable(t *testing.T) {
	rec := identityRecordFixture()
	body, _, err := encodeIdentityRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	valid := string(body)
	for _, tc := range []struct{ name, from, to string }{
		{"v null", `"v":2`, `"v":null`},
		{"v case", `"v":2`, `"V":2`},
		{"v future", `"v":2`, `"v":3`},
		{"v string", `"v":2`, `"v":"2"`},
		{"v decimal", `"v":2`, `"v":2.0`},
		{"v duplicate", `"v":2`, `"v":2,"v":2`},
		{"unknown duplicate", `"v":2`, `"v":2,"x":1,"\u0078":2`},
		{"rules missing", `"rules":1,`, ""},
		{"rules type", `"rules":1`, `"rules":true`},
		{"required null", `"cert_type":"dHlwZQ=="`, `"cert_type":null`},
		{"required case", `"serial_number":`, `"Serial_number":`},
		{"key case", rec.IdentityKey, strings.ToUpper(rec.IdentityKey)},
		{"key prefix", rec.CertifierKey, "04" + rec.CertifierKey[2:]},
		{"key nonhex", rec.CertifierKey, rec.CertifierKey[:65] + "g"},
		{"revocation separator", rec.RevocationOutpoint, strings.Replace(rec.RevocationOutpoint, ".", ":", 1)},
		{"revocation overflow", rec.RevocationOutpoint, rec.RevocationOutpoint[:65] + "4294967296"},
		{"tiebreak mismatch", rec.Tiebreak, rec.Tiebreak[:65] + "3"},
		{"tiebreak syntax", rec.Tiebreak, rec.Tiebreak[:65] + "-1"},
		{"negative time", `"admitted_at":123`, `"admitted_at":-1`},
		{"fractional time", `"admitted_at":123`, `"admitted_at":12.3`},
		{"time overflow", `"admitted_at":123`, `"admitted_at":9223372036854775808`},
		{"fields null", `"fields":{"a":"first","z":"<>&"}`, `"fields":null`},
		{"field null", `"a":"first"`, `"a":null`},
		{"field duplicate", `"a":"first"`, `"a":"first","a":"second"`},
		{"invalid UTF-8 value", `"a":"first"`, "\"userName\":\"\xff\""},
		{"invalid UTF-8 name", `"a":"first"`, "\"\xff\":\"first\""},
		{"surrogate high value", `"a":"first"`, `"a":"a\ud800b"`},
		{"surrogate low value", `"a":"first"`, `"a":"a\uDFFFb"`},
		{"surrogate high name", `"a":"first"`, `"\uDBFF":"first"`},
		{"surrogate low name", `"a":"first"`, `"\udc00":"first"`},
		{"surrogate high omission", `"fields_omitted":[]`, `"fields_omitted":["\ud800"]`},
		{"surrogate low omission", `"fields_omitted":[]`, `"fields_omitted":["\udfff"]`},
		{"surrogate high unknown value", `"v":2`, `"v":2,"future":{"nested":["\uDa00"]}`},
		{"surrogate low unknown name", `"v":2`, `"v":2,"\udF00":null`},
		{"surrogate escaped pair", `"a":"first"`, `"a":"\ud83d\ude00"`},
		{"surrogate after escaped backslash", `"a":"first"`, `"a":"\\\ud800"`},
		{"surrogate after escaped quote", `"a":"first"`, `"a":"\"\ud800"`},
		{"omitted wrong type", `"fields_omitted":[]`, `"fields_omitted":{}`},
		{"omitted null element", `"fields_omitted":[]`, `"fields_omitted":[null]`},
		{"invalid UTF-8 omission", `"fields_omitted":[]`, "\"fields_omitted\":[\"\xff\"]"},
		{"membership overlap", `"fields_omitted":[]`, `"fields_omitted":["a"]`},
		{"membership unsorted", `"fields_omitted":[]`, `"fields_omitted":["b","A"]`},
		{"membership duplicate", `"fields_omitted":[]`, `"fields_omitted":["b","b"]`},
		{"membership false truncation", `"fields_omitted":[]`, `"fields_omitted":[],"fields_omitted_truncated":false`},
		{"membership truncated with fields", `"fields_omitted":[]`, `"fields_omitted":[],"fields_omitted_truncated":true`},
		{"truncated null", `"fields_omitted":[]`, `"fields_omitted":[],"fields_omitted_truncated":null`},
		{"trailing data", valid, valid + "{}"},
		{"non-JSON", valid, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(valid, tc.from, tc.to, 1)
			if bad == valid {
				t.Fatal("invalid fixture did not change the record")
			}
			got := decodeIdentityRecord([]byte(bad), rec.Tiebreak)
			if got.kind != identityRecordUnreadable || got.v1 != nil || got.v2 != nil {
				t.Fatalf("read returned kind %d and records %v, %v", got.kind, got.v1 != nil, got.v2 != nil)
			}
		})
	}
}

func TestIdentityRecordSurrogateRoundTrip(t *testing.T) {
	rec := identityRecordFixture()
	rec.Fields = map[string]string{"literal": `a\ud800b`, "supplementary": "😀"}
	body, _, err := encodeIdentityRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"literal":"a\\ud800b"`, `"supplementary":"😀"`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Fatalf("encoded fields lack %s", want)
		}
	}
	got := decodeIdentityRecord(body, rec.Tiebreak)
	if got.kind != identityRecordV2Kind || !maps.Equal(got.v2.Fields, rec.Fields) {
		t.Fatalf("read returned %+v, want a v2 record with fields %q", got, rec.Fields)
	}
}

func TestIdentityRecordUTF8RoundTrip(t *testing.T) {
	rec := identityRecordFixture()
	rec.Fields = map[string]string{"userName": "a\xffb"}
	body, _, err := encodeIdentityRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeIdentityRecord(body, rec.Tiebreak)
	if got.kind != identityRecordV2Kind || got.v2.Fields["userName"] != "a\uFFFDb" {
		t.Fatalf("read returned %+v, want a v2 record with U+FFFD in userName", got)
	}
}

func TestIdentityRecordOutpointSpelling(t *testing.T) {
	txid := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, suffix string
		readable     bool
	}{
		{"canonical zero", txid + ":0", true},
		{"canonical max", txid + ":4294967295", true},
		{"uppercase txid", strings.ToUpper(txid) + ":2", false},
		{"padded vout", txid + ":02", false},
		{"positive sign", txid + ":+2", false},
		{"negative sign", txid + ":-0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := identityRecordFixture()
			rec.Tiebreak = tc.suffix
			rec.RevocationOutpoint = strings.ToUpper(txid) + ".02"
			body, _, err := encodeIdentityRecord(rec)
			if err != nil {
				t.Fatal(err)
			}
			got := decodeIdentityRecord(body, tc.suffix)
			if tc.readable {
				if got.kind != identityRecordV2Kind || got.v2.RevocationOutpoint != rec.RevocationOutpoint {
					t.Fatalf("read returned %+v, want v2 with certificate outpoint spelling", got)
				}
			} else if got.kind != identityRecordUnreadable {
				t.Fatalf("read returned kind %d for noncanonical item outpoint", got.kind)
			}

			legacy := strings.Replace(string(body), `"v":2,`, "", 1)
			legacyKind := identityRecordUnreadable
			if tc.readable {
				legacyKind = identityRecordV1Kind
			}
			if got := decodeIdentityRecord([]byte(legacy), tc.suffix); got.kind != legacyKind {
				t.Fatalf("legacy read returned kind %d, want %d", got.kind, legacyKind)
			}
		})
	}
}

func TestIdentityRecordSizePolicy(t *testing.T) {
	t.Run("empty pinned", func(t *testing.T) {
		rec := identityRecordFixture()
		rec.Fields = nil
		body, _, err := encodeIdentityRecord(rec)
		if err != nil || !bytes.Contains(body, []byte(`"fields":{},"fields_omitted":[],"admitted_at"`)) {
			t.Fatalf("encoded %s with error %v", body, err)
		}
		got := decodeIdentityRecord(body, rec.Tiebreak)
		if got.kind != identityRecordV2Kind || len(got.v2.Fields) != 0 || len(got.v2.FieldsOmitted) != 0 {
			t.Fatalf("read returned kind %d, want v2 with empty fields and omissions", got.kind)
		}
	})
	t.Run("escaped values", func(t *testing.T) {
		rec := identityRecordFixture()
		nuls := strings.Repeat("\x00", 3900)
		edge := strings.Repeat("<>", 2047)
		rec.Fields = map[string]string{"c": nuls, "a": nuls, "b": nuls, "edge": edge}
		want := []identityOmittedField{{"a", nuls}, {"b", nuls}, {"c", nuls}}
		body, omitted, err := encodeIdentityRecord(rec)
		if err != nil || len(body) > 65536 || !reflect.DeepEqual(omitted, want) ||
			!bytes.Contains(body, []byte(`"fields":{"edge":"`+edge+`"},"fields_omitted":["a","b","c"]`)) {
			t.Fatalf("size %d, omitted %d with error %v", len(body), len(omitted), err)
		}
		got := decodeIdentityRecord(body, rec.Tiebreak)
		if got.kind != identityRecordV2Kind || !maps.Equal(got.v2.Fields, map[string]string{"edge": edge}) ||
			!slices.Equal(got.v2.FieldsOmitted, []string{"a", "b", "c"}) {
			t.Fatalf("read returned kind %d, want v2 with edge inline and a, b, c omitted", got.kind)
		}
	})
	t.Run("largest then greatest name", func(t *testing.T) {
		rec := identityRecordFixture()
		regular := strings.Repeat("x", 4093)
		largest := regular + "<"
		rec.Fields = map[string]string{"0": largest, "over": largest + ">"}
		for name := 'a'; name <= 'p'; name++ {
			rec.Fields[string(name)] = regular
		}
		// These two ASCII characters only fit at the boundary with HTML escaping off.
		rec.Fields["fits"] = strings.Repeat("<>", 2047)
		original := maps.Clone(rec.Fields)
		body, omitted, err := encodeIdentityRecord(rec)
		again, againOmitted, againErr := encodeIdentityRecord(rec)
		if err != nil || againErr != nil || len(body) > 65536 || !bytes.Equal(body, again) ||
			!reflect.DeepEqual(omitted, againOmitted) || !maps.Equal(rec.Fields, original) {
			t.Fatalf("non-deterministic encoding or size %d, errors %v / %v", len(body), err, againErr)
		}
		got := decodeIdentityRecord(body, rec.Tiebreak)
		want := []identityOmittedField{{"0", largest}, {"fits", rec.Fields["fits"]}, {"over", largest + ">"}, {"p", regular}}
		if got.kind != identityRecordV2Kind || !reflect.DeepEqual(omitted, want) ||
			!slices.Equal(got.v2.FieldsOmitted, []string{"0", "fits", "over", "p"}) ||
			len(got.v2.Fields) != 15 || got.v2.FieldsOmittedTruncated {
			t.Fatalf("omitted %d fields, decoded kind %d", len(omitted), got.kind)
		}
	})
	t.Run("names alone", func(t *testing.T) {
		rec := identityRecordFixture()
		a, b, c := strings.Repeat("a", 30000), strings.Repeat("b", 30000), strings.Repeat("c", 7000)
		rec.Fields = map[string]string{c: "three", b: "two", a: "one"}
		body, omitted, err := encodeIdentityRecord(rec)
		got := decodeIdentityRecord(body, rec.Tiebreak)
		if err != nil || len(body) > 65536 || got.kind != identityRecordV2Kind ||
			!got.v2.FieldsOmittedTruncated || len(got.v2.Fields) != 0 ||
			!slices.Equal(got.v2.FieldsOmitted, []string{a, b}) ||
			!reflect.DeepEqual(omitted, []identityOmittedField{{a, "one"}, {b, "two"}}) {
			t.Fatalf("size %d, omitted %d, decoded kind %d, error %v", len(body), len(omitted), got.kind, err)
		}
	})
}

func TestIdentityOrderKey(t *testing.T) {
	a, b := chainhash.Hash{31: 1}, chainhash.Hash{31: 2}
	legacy := []string{a.String() + ":10", a.String() + ":2", b.String() + ":1"}
	keys := make([]string, 0, 3)
	for _, op := range []transaction.Outpoint{{Txid: b, Index: 1}, {Txid: a, Index: 2}, {Txid: a, Index: 10}} {
		key, err := identityOrderKey(123, &op)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, string(key))
	}
	slices.Sort(keys)
	for i, suffix := range legacy {
		if want := "7fffffffffffff84:" + suffix; keys[i] != want {
			t.Errorf("key %d = %q, want %q", i, keys[i], want)
		}
	}
	newest, err := identityOrderKey(math.MaxInt64, &transaction.Outpoint{Txid: b})
	if err != nil || string(newest) != "0000000000000000:"+b.String()+":0" || string(newest) >= keys[0] {
		t.Fatalf("newest key = %q, %v", newest, err)
	}
	if _, err := identityOrderKey(-1, &transaction.Outpoint{Txid: a}); err == nil {
		t.Fatal("negative timestamp accepted")
	}
}

package peerhygiene

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

func stdAnswer(body []byte) (*lookup.LookupAnswer, error) {
	answer := &lookup.LookupAnswer{}
	err := json.Unmarshal(body, answer)
	return answer, err
}

// compatBodies are answers encoding/json reads and decodeJSONAnswer must read
// to the same values.
// unescapeMarker turns each "~u" of a fixture into a JSON unicode escape.
func unescapeMarker(text string) string { return strings.ReplaceAll(text, "~u", "\x5cu") }

var compatBodies = map[string]string{
	"null":                  `null`,
	"empty object":          `{}`,
	"type only":             `{"type":"freeform"}`,
	"honest freeform":       `{"type":"freeform","result":{"a":[1,2.5,-3e2,true,false,null,"x"],"b":{"c":{}},"d":[]}}`,
	"output list":           `{"type":"output-list","outputs":[{"beef":"AQID","outputIndex":3},{"beef":"","outputIndex":0},{"beef":null}]}`,
	"empty outputs":         `{"outputs":[]}`,
	"null outputs":          `{"outputs":null,"result":null,"type":null}`,
	"null output item":      `{"outputs":[null,{"beef":"AA=="}]}`,
	"number array beef":     `{"outputs":[{"beef":[0,1,255,null,7],"outputIndex":4294967295}]}`,
	"empty number array":    `{"outputs":[{"beef":[]}]}`,
	"case folded names":     `{"TYPE":"a","Outputs":[{"BEEF":"AQ==","OutputIndex":9}],"RESULT":1}`,
	"escaped names":         `{"typ~u0065":"a","outp~u0075ts":[{"b~u0065ef":"AQ==","output~u0049ndex":2}],"r~u0065sult":[1]}`,
	"kelvin and long s":     "{\"Key\":1,\"outputſ\":[{}]}",
	"unknown members":       `{"zzz":{"deep":[1,{"x":"y"}]},"type":"t","extra":[[[]]],"result":"r","a\u0000":0}`,
	"duplicate members":     `{"type":"a","type":"b","result":1,"result":{"k":1,"k":2},"outputs":[{"beef":"AQ=="}]}`,
	"whitespace":            " \t\r\n{ \"type\" : \"t\" , \"result\" : [ 1 , { \"a\" : null } ] }\n ",
	"string escapes":        `{"result":"q\" b\\ s\/ \b\f\n\r\t ~u00e9 ~u20ac ~uD83D~uDE00 end"}`,
	"unpaired surrogates":   `{"result":["~uD800","~uDC00","~uD800x","~uD800~u0041","~uD83D~uDE00~uD800"]}`,
	"escaped keys":          `{"result":{"~u0041\n":1,"~uD800":2,"k\"":3}}`,
	"malformed utf8":        "{\"result\":[\"\xff\xfe\",\"a\xc3\",\"\xed\xa0\x80\"],\"x\xff\":1}",
	"number spellings":      `{"result":[0,-0,0.0,1e0,1E+2,1e-2,123456789012345678901234567890,0.000001,1e21,5e-324,1.7976931348623157e308]}`,
	"deeply nested honest":  `{"result":` + strings.Repeat(`[`, 100) + strings.Repeat(`]`, 100) + `}`,
	"long keys and strings": `{"result":{"` + strings.Repeat("k", 5000) + `":"` + strings.Repeat("v", 7000) + `"}}`,
	"unicode strings":       `{"result":["héllo","日本語","😀",""]}`,
	"base64 slashes":        `{"outputs":[{"beef":"\/\/\/\/","outputIndex":1}]}`,
	"trailing zeros index":  `{"outputs":[{"outputIndex":0}]}`,
}

func TestDecodeJSONAnswer_ReadsWhatEncodingJSONReads(t *testing.T) {
	for name, text := range compatBodies {
		t.Run(name, func(t *testing.T) {
			body := []byte(unescapeMarker(text))
			want, werr := stdAnswer(body)
			if werr != nil {
				t.Fatalf("encoding/json refuses the fixture: %v", werr)
			}
			got, err := decodeJSONAnswer(body)
			if err != nil {
				t.Fatalf("decodeJSONAnswer: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("decoded %#v, want %#v", got, want)
			}
			// What is handed on decodes to the same answer, by either decoder.
			handed := encodeJSONAnswer(got)
			if std, err := stdAnswer(handed); err != nil || !sameAnswer(std, want) {
				t.Fatalf("encoding/json reads the handed-on %s as %#v, %v; want %#v", handed, std, err, want)
			}
			if again, err := decodeJSONAnswer(handed); err != nil || !sameAnswer(again, want) {
				t.Fatalf("decodeJSONAnswer reads the handed-on %s as %#v, %v", handed, again, err)
			}
		})
	}
}

// sameAnswer compares two answers, a missing BEEF and an empty one as equal.
func sameAnswer(a, b *lookup.LookupAnswer) bool {
	if a.Type != b.Type || !reflect.DeepEqual(a.Result, b.Result) || len(a.Outputs) != len(b.Outputs) || (a.Outputs == nil) != (b.Outputs == nil) {
		return false
	}
	for i := range a.Outputs {
		x, y := a.Outputs[i], b.Outputs[i]
		if (x == nil) != (y == nil) || x != nil && (x.OutputIndex != y.OutputIndex || !bytes.Equal(x.Beef, y.Beef)) {
			return false
		}
	}
	return true
}

// Repeated members of the answer take the last, as encoding/json does for
// every member but "outputs", where it merges the later array into the
// earlier one's elements. The handed-on body holds only the last.
func TestDecodeJSONAnswer_RepeatedOutputsTakeTheLast(t *testing.T) {
	got, err := decodeJSONAnswer([]byte(`{"outputs":[{"beef":"AQ==","outputIndex":5},{"beef":"Ag=="}],"outputs":[{"outputIndex":7}]}`))
	if err != nil || len(got.Outputs) != 1 || got.Outputs[0].OutputIndex != 7 || got.Outputs[0].Beef != nil {
		t.Fatalf("decoded %#v, %v", got, err)
	}
}

var refusedBodies = map[string]string{
	"empty":                  ``,
	"truncated":              `{"type":"a"`,
	"trailing text":          `{"type":"a"} x`,
	"two documents":          `{} {}`,
	"array":                  `[]`,
	"string":                 `"x"`,
	"number":                 `1`,
	"bare word":              `nul`,
	"type is a number":       `{"type":1}`,
	"type is an object":      `{"type":{}}`,
	"outputs is an object":   `{"outputs":{}}`,
	"outputs is a string":    `{"outputs":"x"}`,
	"output is a number":     `{"outputs":[1]}`,
	"output is an array":     `{"outputs":[[]]}`,
	"beef is a number":       `{"outputs":[{"beef":1}]}`,
	"beef is an object":      `{"outputs":[{"beef":{}}]}`,
	"beef is bad base64":     `{"outputs":[{"beef":"!!"}]}`,
	"beef byte over 255":     `{"outputs":[{"beef":[256]}]}`,
	"beef byte negative":     `{"outputs":[{"beef":[-1]}]}`,
	"beef byte fraction":     `{"outputs":[{"beef":[1.5]}]}`,
	"beef byte exponent":     `{"outputs":[{"beef":[1e2]}]}`,
	"beef element a string":  `{"outputs":[{"beef":["1"]}]}`,
	"index negative":         `{"outputs":[{"outputIndex":-1}]}`,
	"index fraction":         `{"outputs":[{"outputIndex":1.5}]}`,
	"index exponent":         `{"outputs":[{"outputIndex":1e2}]}`,
	"index past uint32":      `{"outputs":[{"outputIndex":4294967296}]}`,
	"index a string":         `{"outputs":[{"outputIndex":"1"}]}`,
	"result number too big":  `{"result":1e999}`,
	"leading zero":           `{"result":01}`,
	"lone minus":             `{"result":-}`,
	"bare dot":               `{"result":1.}`,
	"plus sign":              `{"result":+1}`,
	"missing comma":          `{"a":1 "b":2}`,
	"trailing comma":         `{"a":1,}`,
	"trailing array comma":   `{"result":[1,]}`,
	"single quotes":          `{'a':1}`,
	"unquoted key":           `{a:1}`,
	"raw control in string":  "{\"result\":\"a\tb\"}",
	"bad escape":             `{"result":"\x"}`,
	"short unicode escape":   `{"result":"\u12"}`,
	"non-hex unicode escape": `{"result":"\u12g4"}`,
	"unterminated string":    `{"result":"abc}`,
	"unterminated escape":    `{"result":"abc\`,
	"unknown member broken":  `{"zzz":[1,,2]}`,
}

func TestDecodeJSONAnswer_RefusesWhatEncodingJSONRefuses(t *testing.T) {
	for name, text := range refusedBodies {
		t.Run(name, func(t *testing.T) {
			body := []byte(text)
			if _, err := stdAnswer(body); err == nil {
				t.Fatal("encoding/json accepts the fixture")
			}
			if answer, err := decodeJSONAnswer(body); err == nil {
				t.Fatalf("decodeJSONAnswer accepted it as %#v", answer)
			}
		})
	}
}

// Mutating the fixtures at random, the decoder must refuse whatever
// encoding/json refuses and read the rest to the same values.
func TestDecodeJSONAnswer_AgreesWithEncodingJSONOnMutatedBodies(t *testing.T) {
	rng := rand.New(rand.NewSource(20261222))
	var seeds [][]byte
	for _, text := range compatBodies {
		if len(text) < 600 {
			seeds = append(seeds, []byte(unescapeMarker(text)))
		}
	}
	for _, text := range refusedBodies {
		seeds = append(seeds, []byte(text))
	}
	alphabet := []byte(`{}[]",:\ux0123456789.-+eEtrfalsn/ ` + "\n\t\xff")
	var agreedValid, agreedInvalid int
	for iteration := 0; iteration < 60000; iteration++ {
		body := bytes.Clone(seeds[rng.Intn(len(seeds))])
		for edits := rng.Intn(4); edits >= 0 && len(body) > 0; edits-- {
			at := rng.Intn(len(body))
			switch rng.Intn(3) {
			case 0:
				body[at] = alphabet[rng.Intn(len(alphabet))]
			case 1:
				body = append(body[:at], body[at+1:]...)
			default:
				body = append(body[:at], append([]byte{alphabet[rng.Intn(len(alphabet))]}, body[at:]...)...)
			}
		}
		want, werr := stdAnswer(body)
		got, err := decodeJSONAnswer(body)
		switch {
		case werr != nil && err == nil:
			t.Fatalf("decodeJSONAnswer accepted %q, which encoding/json refuses: %v", body, werr)
		case werr == nil && err != nil:
			t.Fatalf("decodeJSONAnswer refused %q, which encoding/json reads: %v", body, err)
		case werr == nil && !reflect.DeepEqual(got, want):
			t.Fatalf("%q decoded as %#v, want %#v", body, got, want)
		case werr == nil:
			agreedValid++
		default:
			agreedInvalid++
		}
	}
	t.Logf("%d bodies read alike, %d refused alike", agreedValid, agreedInvalid)
	if agreedValid < 1000 || agreedInvalid < 1000 {
		t.Fatalf("the mutations produced too few of one kind: %d read, %d refused", agreedValid, agreedInvalid)
	}
}

// The handed-on body is the same answer in the simple form: no repeated or
// unknown members, no escapes beyond the necessary ones.
func TestPrepareLookupAnswer_HandsOnTheAnswerItChecked(t *testing.T) {
	beef := txBEEF(t, adTx(1))
	text := base64.StdEncoding.EncodeToString(beef)
	body := []byte(`{"unknown":[1,2,3],"type":"output-list","type":"output-list","outputs":[{"beef":"` +
		strings.ReplaceAll(text, "/", `\/`) + `","outputIndex":0,"zzz":1}],"result":"~uD800 ~u00e9"}`)
	body = []byte(unescapeMarker(string(body)))
	outType, handed, err := PrepareLookupAnswer("application/json", body)
	if err != nil || outType != "application/json" {
		t.Fatalf("PrepareLookupAnswer: %q, %v", outType, err)
	}
	if bytes.Contains(handed, []byte("unknown")) || bytes.Contains(handed, []byte("zzz")) || bytes.Contains(handed, []byte(`\u`)) {
		t.Fatalf("handed-on body keeps what it should have dropped: %s", handed)
	}
	want := fmt.Sprintf(`{"type":"output-list","outputs":[{"beef":"%s","outputIndex":0}],"result":"� é"}`, text)
	wantAnswer, werr := stdAnswer([]byte(want))
	handedAnswer, herr := stdAnswer(handed)
	if werr != nil || herr != nil || !sameAnswer(handedAnswer, wantAnswer) {
		t.Fatalf("handed on %s, which decodes to %#v (%v); want %#v (%v)", handed, handedAnswer, herr, wantAnswer, werr)
	}
}

// unquotedLen counts exactly what appendUnquoted writes, on every kind of
// escape and malformed byte, so the copy is allocated at its size.
func TestUnquotedLen_MatchesTheText(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	pieces := []string{"a", "z", "\x5cn", "\x5c/", "\x5c\"", "\x5c\x5c", "\x5cu0041", "\x5cu00e9", "\x5cu20ac", "\x5cuD800", "\x5cuDC00",
		"\x5cuD83D", "\x5cuDE00", "\x5cuD83D\x5cuDE00", "\xff", "\xc3", "\xed\xa0\x80", "é", "€", "😀"}
	for i := 0; i < 20000; i++ {
		var sb strings.Builder
		for n := rng.Intn(12); n >= 0; n-- {
			sb.WriteString(pieces[rng.Intn(len(pieces))])
		}
		raw := []byte(sb.String())
		if got, want := unquotedLen(raw), len(appendUnquoted(nil, raw)); got != want {
			t.Fatalf("unquotedLen(%q) = %d, text is %d bytes", raw, got, want)
		}
	}
}

// A real BEEF given as a JSON number array passes the guard, is handed on in
// the simple form, and decodes again to the same bytes and output index.
func TestPrepareLookupAnswer_NumberArrayBEEFRoundTrip(t *testing.T) {
	beef := txBEEF(t, adTx(3))
	body := []byte(`{"type":"output-list","outputs":[{"beef":` + jsonNumberArray(beef) + `,"outputIndex":0}]}`)
	outType, handed, err := PrepareLookupAnswer("application/json", body)
	if err != nil || outType != "application/json" {
		t.Fatalf("PrepareLookupAnswer: %q, %v", outType, err)
	}
	for name, raw := range map[string][]byte{"the peer's body": body, "the body handed on": handed} {
		answer, err := decodeLookupAnswer("application/json", raw)
		if err != nil || len(answer.Outputs) != 1 {
			t.Fatalf("decodeLookupAnswer of %s: %v", name, err)
		}
		if out := answer.Outputs[0]; !bytes.Equal(out.Beef, beef) || out.OutputIndex != 0 {
			t.Fatalf("%s decodes to %d BEEF bytes at index %d, want %d at 0", name, len(out.Beef), out.OutputIndex, len(beef))
		}
	}
}

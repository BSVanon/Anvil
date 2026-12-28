package gateway

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const siteConfigTestIndex = "index.html"

func listedSiteConfigTestMap() map[string]string {
	return map[string]string{
		"_anvil/site.json":    testOutpoint(1, 0),
		siteConfigTestIndex:   testOutpoint(2, 0),
		"nested.html":         testOutpoint(3, 0),
		"_anvil/private.html": testOutpoint(4, 0),
	}
}

func TestEvaluateSiteConfigStrictJSON(t *testing.T) {
	mapPaths := listedSiteConfigTestMap()
	const v1 = `{"v":1}`
	atSize := v1 + strings.Repeat(" ", 65_536-len(v1))
	nested := func(arrays int) string {
		return `{"v":1,"ignored":` + strings.Repeat("[", arrays) + "0" + strings.Repeat("]", arrays) + "}"
	}
	tokens := func(items int) string {
		return `{"v":1,"ignored":[` + strings.Repeat("0,", items-1) + "0]}"
	}
	for _, tc := range []struct {
		name, raw, issue string
	}{
		{"version first", `{"v":1,"ignored":{"future":true}}`, ""},
		{"version last", `{"ignored":{"future":true},"v":1}`, ""},
		{"duplicate top", `{"v":1,"v":1}`, "duplicate_key"},
		{"duplicate header", `{"v":1,"headers":{"Referrer-Policy":"same-origin","Referrer-Policy":"no-referrer"}}`, "duplicate_key"},
		{"duplicate fallback member", `{"v":1,"fallback":[{"prefix":"a/","prefix":"b/","file":"index.html"}]}`, "duplicate_key"},
		{"duplicate unknown nested", `{"v":1,"ignored":[{"a":0,"\u0061":1}]}`, "duplicate_key"},
		{"duplicate unknown top", `{"v":1,"ignored":null,"ignored":0}`, "duplicate_key"},
		{"duplicate name without colon", `{"v":1,"v"}`, "invalid_json"},
		{"duplicate name without value", `{"v":1,"v":}`, "invalid_json"},
		{"incomplete duplicate value", `{"v":1,"v":{"x":1}`, "invalid_json"},
		{"malformed member after duplicate", `{"v":1,"v":1,"other":}`, "invalid_json"},
		{"distinct case in unknown object", `{"v":1,"ignored":{"a":0,"A":1}}`, ""},
		{"unpaired name and replacement name", `{"v":1,"future":{"\ud800":0,"�":1}}`, "invalid_json"},
		{"lone low surrogate", `{"v":1,"future":["\uDFFF"]}`, "invalid_json"},
		{"high surrogate followed by non-low escape", `{"v":1,"future":"\ud800\u0061"}`, "invalid_json"},
		{"paired surrogate name", `{"v":1,"future":{"\uD83D\uDE00":0,"�":1}}`, ""},
		{"paired and literal duplicate", `{"v":1,"future":{"\uD83D\uDE00":0,"😀":1}}`, "duplicate_key"},
		{"literal backslash before surrogate spelling", `{"v":1,"future":"\\ud800"}`, ""},
		{"BOM", "\xef\xbb\xbf" + v1, "invalid_json"},
		{"invalid UTF-8", `{"v":1,"ignored":"` + "\xff" + `"}`, "invalid_json"},
		{"array", `[1]`, "invalid_json"},
		{"number", "1", "invalid_json"},
		{"string", `"1"`, "invalid_json"},
		{"null", "null", "invalid_json"},
		{"empty", "", "invalid_json"},
		{"malformed", `{"v":1,"ignored":[0,]}`, "invalid_json"},
		{"trailing object", v1 + " {}", "invalid_json"},
		{"trailing byte", v1 + " x", "invalid_json"},
		{"depth 8", nested(7), ""},
		{"depth 9", nested(8), "invalid_json"},
		{"4096 tokens", tokens(4089), ""},
		{"4097 tokens", tokens(4090), "invalid_json"},
		{"65536 bytes", atSize, ""},
		{"65537 bytes", atSize + " ", "too_large"},
		{"fractional version", `{"v":1.0}`, "unknown_version"},
		{"exponential version", `{"v":1e0}`, "unknown_version"},
		{"string version", `{"v":"1"}`, "unknown_version"},
		{"other version", `{"v":2}`, "unknown_version"},
		{"missing version", `{}`, "unknown_version"},
		{"object version", `{"v":{}}`, "unknown_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateSiteConfig([]byte(tc.raw), mapPaths)
			if !got.Listed || got.Applied != (tc.issue == "") ||
				len(got.Headers)+len(got.Fallbacks)+len(got.DroppedHeaders) != 0 {
				t.Fatalf("unexpected config: %+v", got)
			}
			if tc.issue != "" {
				requireSiteConfigIssues(t, got, SiteConfigIssue{Code: tc.issue, Count: 1})
			} else {
				requireSiteConfigIssues(t, got)
			}
		})
	}
	got := EvaluateSiteConfig([]byte(v1), nil)
	if got.Listed || got.Applied || len(got.Issues) != 0 {
		t.Fatalf("unexpected config for an unlisted file: %+v", got)
	}
}

func TestEvaluateSiteConfigFallback(t *testing.T) {
	mapPaths := listedSiteConfigTestMap()
	for _, tc := range []struct {
		prefix string
		valid  bool
	}{
		{"claim/", true}, {"@", true}, {"pay/x/", true}, {"a", true}, {"a..", true},
		{"content-suffix/", true}, {"_anvil-suffix/", true}, {".well-known-suffix/", true},
		{strings.Repeat("a", 512), true}, {strings.Repeat("a", 511) + "/", true},
		{strings.Repeat("é", 256), true},
		{"", false}, {"/x", false}, {"a//b", false}, {"a//", false},
		{"a/./b", false}, {"a/../b", false}, {"./", false}, {"..", false},
		{"content/x", false}, {"content", false}, {"_anvil/", false}, {"_anvil", false}, {"_anvil/x", false},
		{".well-known/", false}, {".well-known", false}, {".well-known/x", false},
		{`a\b`, false}, {"a?b", false}, {"a#b", false}, {"a\x01b", false}, {"a\u0085b", false},
		{strings.Repeat("a", 513), false}, {strings.Repeat("a", 512) + "/", false},
		{strings.Repeat("é", 256) + "/", false},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			raw := makeFallbackSiteConfig(t, []Fallback{{Prefix: tc.prefix, File: siteConfigTestIndex}})
			got := EvaluateSiteConfig(raw, mapPaths)
			if !got.Applied {
				t.Fatalf("fallback affected config validity: %+v", got)
			}
			if tc.valid {
				want := []Fallback{{Prefix: tc.prefix, File: siteConfigTestIndex}}
				if !slices.Equal(got.Fallbacks, want) {
					t.Fatalf("fallbacks = %+v, want %+v", got.Fallbacks, want)
				}
				requireSiteConfigIssues(t, got)
			} else {
				if len(got.Fallbacks) != 0 {
					t.Fatalf("invalid prefix accepted: %+v", got.Fallbacks)
				}
				requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "fallback_invalid", Count: 1})
			}
		})
	}

	raw := []byte(`{"v":1,"fallback":[
		{"prefix":"pay/","file":"index.html"},
		{"prefix":"pay/x/","file":"nested.html"},
		{"prefix":"pay/","file":"nested.html"},
		{"prefix":"absent/","file":"missing.html"},
		{"prefix":"private/","file":"_anvil/private.html"},
		{"prefix":"con","file":"index.html"},
		{"prefix":"_an","file":"index.html"},
		{"prefix":".well","file":"index.html"},
		{"prefix":"@","file":"index.html"},
		{"file":"index.html"}, null, {"prefix":"invalid/","file":4},
		{"prefix":"ignored/","file":"missing.html"},
		{"prefix":"ignored/","file":"index.html"}
	]}`)
	got := EvaluateSiteConfig(raw, mapPaths)
	requireSiteConfigIssues(t, got,
		SiteConfigIssue{Code: "fallback_duplicate", Count: 1},
		SiteConfigIssue{Code: "fallback_file_missing", Count: 2},
		SiteConfigIssue{Code: "fallback_invalid", Count: 4})
	for _, tc := range []struct{ path, file string }{
		{"pay/x/y", "nested.html"}, {"/pay/x/y", "nested.html"}, {"/pay/z", "index.html"},
		{"pay/", "index.html"}, {"@tag", "index.html"}, {"ignored/a", "index.html"},
		{"pay", ""}, {"PAY/x/y", ""}, {"/", ""}, {"", ""}, {"absent/x", ""}, {"private/x", ""},
		{"content", ""}, {"/content/x", ""}, {"/_anvil/site.json", ""}, {"/.well-known/x", ""},
		{"contest", "index.html"}, {"_an-example", "index.html"}, {".well-example", "index.html"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			file, ok := got.MatchFallback(tc.path)
			if file != tc.file || ok != (tc.file != "") {
				t.Fatalf("MatchFallback(%q) = %q, %v, want %q", tc.path, file, ok, tc.file)
			}
		})
	}
}

func TestEvaluateSiteConfigFallbackSurrogates(t *testing.T) {
	mapPaths := listedSiteConfigTestMap()
	mapPaths["�.html"] = testOutpoint(5, 0)
	mapPaths["😀.html"] = testOutpoint(6, 0)
	for _, file := range []string{`\ud800.html`, `\udfff.html`} {
		t.Run(file, func(t *testing.T) {
			raw := []byte(`{"v":1,"fallback":[{"prefix":"a/","file":"` + file + `"}]}`)
			got := EvaluateSiteConfig(raw, mapPaths)
			if got.Applied || len(got.Fallbacks) != 0 {
				t.Fatalf("invalid fallback target %q was applied: %+v", file, got)
			}
			requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "invalid_json", Count: 1})
		})
	}
	raw := []byte(`{"v":1,"fallback":[{"prefix":"a/","file":"\ud83d\ude00.html"}]}`)
	got := EvaluateSiteConfig(raw, mapPaths)
	if file, ok := got.MatchFallback("/a/miss"); !got.Applied || !ok || file != "😀.html" {
		t.Fatalf("paired surrogate target did not match the exact key: %+v", got)
	}
	requireSiteConfigIssues(t, got)
}

func TestEvaluateSiteConfigFallbackLimit(t *testing.T) {
	mapPaths := listedSiteConfigTestMap()
	entries := make([]Fallback, 65)
	for i := range entries {
		entries[i] = Fallback{Prefix: fmt.Sprintf("p%d/", i), File: siteConfigTestIndex}
	}
	atLimit := EvaluateSiteConfig(makeFallbackSiteConfig(t, entries[:64]), mapPaths)
	if len(atLimit.Fallbacks) != 64 || len(atLimit.Headers) != 1 {
		t.Fatalf("at limit: %d fallbacks, headers %+v", len(atLimit.Fallbacks), atLimit.Headers)
	}
	requireSiteConfigIssues(t, atLimit)
	for _, tc := range []struct {
		raw   []byte
		issue string
	}{
		{makeFallbackSiteConfig(t, entries), "fallback_limit"},
		{[]byte(`{"v":1,"fallback":{},"headers":{"Referrer-Policy":"same-origin"}}`), "fallback_invalid"},
	} {
		got := EvaluateSiteConfig(tc.raw, mapPaths)
		if !got.Applied || len(got.Fallbacks) != 0 ||
			!slices.Equal(got.Headers, []SiteHeader{{"Referrer-Policy", "same-origin"}}) {
			t.Fatalf("fallback rejection affected valid headers: %+v", got)
		}
		requireSiteConfigIssues(t, got, SiteConfigIssue{Code: tc.issue, Count: 1})
	}
}

func TestEvaluateSiteConfigHeaders(t *testing.T) {
	mapPaths := listedSiteConfigTestMap()
	want := []SiteHeader{
		{"Content-Security-Policy", " default-src 'none' "},
		{"Strict-Transport-Security", "max-age=1"},
		{"Referrer-Policy", "no-referrer"},
		{"Permissions-Policy", "camera=()"},
	}
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"lower", []string{"content-security-policy", "strict-transport-security", "referrer-policy", "permissions-policy"}},
		{"upper", []string{"CONTENT-SECURITY-POLICY", "STRICT-TRANSPORT-SECURITY", "REFERRER-POLICY", "PERMISSIONS-POLICY"}},
		{"mixed", []string{"CoNTent-SEcurity-PolICy", "Strict-TRansport-SECURity", "REferrer-Policy", "PerMISSIONS-Policy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := make(map[string]any, len(want))
			for i, key := range tc.keys {
				fields[key] = want[i].Value
			}
			got := EvaluateSiteConfig(makeHeaderSiteConfig(t, fields), mapPaths)
			if !got.Applied || !slices.Equal(got.Headers, want) || len(got.DroppedHeaders) != 0 {
				t.Fatalf("unexpected headers: %+v", got)
			}
			requireSiteConfigIssues(t, got)
		})
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"CR", `"a\rb"`}, {"LF", `"a\nb"`}, {"NUL", `"a\u0000b"`}, {"tab", `"a\tb"`},
		{"DEL", `"\u007f"`}, {"non-ASCII escape", `"\u00ff"`}, {"non-ASCII literal", `"é"`},
		{"empty", `""`}, {"4097 bytes", `"` + strings.Repeat("a", 4097) + `"`},
		{"number", "1"}, {"array", "[]"}, {"null", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"v":1,"headers":{"Referrer-Policy":"no-referrer","Content-Security-Policy":` + tc.raw + `}}`)
			got := EvaluateSiteConfig(raw, mapPaths)
			if !got.Applied || !slices.Equal(got.Headers, want[2:3]) || !slices.Equal(got.DroppedHeaders, []string{want[0].Name}) {
				t.Fatalf("unexpected header drop: %+v", got)
			}
			requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "header_invalid", Count: 1})
		})
	}
	fields := map[string]any{
		"X-Frame-Options": "DENY", "permiſsions-policy": "camera=()",
		"Referrer-Policy": "no-referrer", "referrer-policy": "same-origin",
		"Content-Security-Policy": strings.Repeat("~", 4096),
	}
	got := EvaluateSiteConfig(makeHeaderSiteConfig(t, fields), mapPaths)
	if !slices.Equal(got.Headers, []SiteHeader{{want[0].Name, strings.Repeat("~", 4096)}}) ||
		!slices.Equal(got.DroppedHeaders, []string{want[2].Name}) {
		t.Fatalf("unexpected header result: %+v", got)
	}
	requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "header_unknown", Count: 2}, SiteConfigIssue{Code: "header_duplicate", Count: 1})
	got = EvaluateSiteConfig([]byte(`{"v":1,"headers":[]}`), mapPaths)
	if !got.Applied || len(got.Headers)+len(got.DroppedHeaders) != 0 {
		t.Fatalf("unexpected header shape result: %+v", got)
	}
	requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "header_invalid", Count: 1})
}

func TestValidateHSTS(t *testing.T) {
	// RFC 6797 §6.1 gives "directive-value = token | quoted-string", says
	// "All directives MUST appear only once", and says to "ignore the unrecognized directives".
	// §6.1.1 gives "max-age-value = delta-seconds" after "quoted-string unescaping, if necessary".
	// The site-config contract adds the 10-digit cap and valueless preload.
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"max-age=31536000", true}, {"max-age=31536000; includeSubDomains", true},
		{"MAX-AGE=1; preload", true}, {"includeSubDomains; max-age=5", true},
		{`max-age="1"`, true}, {`max-age="\1"`, true},
		{`max-age=1; extension="a;b"`, true}, {`max-age=1; extension=token`, true},
		{`extension="a\";b"; max-age=1`, true},
		{`max-age=1; extension="a;b`, false}, {`max-age=1; extension="a"b`, false},
		{`max-age=1; extension="a;b"; EXTENSION=token`, false},
		{`max-age="0123456789"; extension=Token`, true}, {" ; max-age = 0 ; ; extension-token ; ", true},
		{"\tmax-age\t=\t1\t; PRELOAD\t", true},
		{"includeSubDomains", false}, {"max-age=", false}, {"max-age=abc", false},
		{"max-age=1; MAX-AGE=2", false},
		{"max-age=1; includeSubDomains; includeSubDomains", false},
		{"max-age=12345678901", false}, {"max-age=-1", false}, {"max-age=+1", false},
		{`max-age="1`, false}, {`max-age=" 1 "`, false}, {"max-age=１", false},
		{"max-age=1; preload=", false}, {"max-age=1; includeSubDomains=yes", false},
		{"max-age=1; invalid name", false}, {"max-age=1; extension=a,b", false},
		{"max-age=1; extension; EXTENSION", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if got := ValidateHSTS(tc.value); got != tc.valid {
				t.Fatalf("ValidateHSTS(%q) = %v, want %v", tc.value, got, tc.valid)
			}
			// JSON header values reject tabs before semantic validation.
			wantHeader := tc.valid && !strings.Contains(tc.value, "\t")
			fields := map[string]any{"Strict-Transport-Security": tc.value, "Referrer-Policy": "no-referrer"}
			got := EvaluateSiteConfig(makeHeaderSiteConfig(t, fields), listedSiteConfigTestMap())
			if wantHeader {
				if len(got.Headers) != 2 || got.Headers[0] != (SiteHeader{"Strict-Transport-Security", tc.value}) ||
					len(got.DroppedHeaders) != 0 {
					t.Fatalf("valid HSTS was not applied verbatim: %+v", got)
				}
				requireSiteConfigIssues(t, got)
			} else {
				if !slices.Equal(got.Headers, []SiteHeader{{"Referrer-Policy", "no-referrer"}}) ||
					!slices.Equal(got.DroppedHeaders, []string{"Strict-Transport-Security"}) {
					t.Fatalf("invalid HSTS affected the wrong headers: %+v", got)
				}
				requireSiteConfigIssues(t, got, SiteConfigIssue{Code: "header_invalid", Count: 1})
			}
		})
	}
}

func TestSiteConfigHeadersForTransport(t *testing.T) {
	// RFC 6797 §7.2 forbids STS in responses "conveyed over non-secure transport".
	config := EvaluateSiteConfig([]byte(`{"v":1,"headers":{"strict-transport-security":"max-age=1","referrer-policy":"no-referrer"}}`), listedSiteConfigTestMap())
	referrer := SiteHeader{"Referrer-Policy", "no-referrer"}
	hsts := SiteHeader{"Strict-Transport-Security", "max-age=1"}
	plain, secure := config.HeadersFor(false), config.HeadersFor(true)
	if !slices.Equal(plain, []SiteHeader{referrer}) || !slices.Equal(secure, []SiteHeader{hsts, referrer}) {
		t.Fatalf("HTTP headers = %+v, TLS headers = %+v", plain, secure)
	}
	plain[0], secure[0] = SiteHeader{}, SiteHeader{}
	if !slices.Equal(config.Headers, []SiteHeader{hsts, referrer}) {
		t.Fatalf("mutating response headers altered the evaluated config: %+v", config)
	}
}

func TestEvaluateSiteConfigLegacyCollision(t *testing.T) {
	for _, raw := range []string{
		`{"v":1}`,
		`{"v":1,"headers":{"Referrer-Policy":"no-referrer"}}`,
		`{"v":1,"fallback":[{"prefix":"a/","file":"index.html"}]}`,
	} {
		t.Run(raw, func(t *testing.T) {
			got := EvaluateSiteConfig([]byte(raw), listedSiteConfigTestMap())
			if !got.Listed || !got.Applied {
				t.Fatalf("legacy ordinary file containing valid v1 config: %+v", got)
			}
			requireSiteConfigIssues(t, got)
		})
	}
}

func makeFallbackSiteConfig(t *testing.T, entries []Fallback) []byte {
	t.Helper()
	items := make([]map[string]string, 0, len(entries))
	for _, entry := range entries {
		items = append(items, map[string]string{"prefix": entry.Prefix, "file": entry.File})
	}
	raw, err := json.Marshal(map[string]any{
		"v": 1, "fallback": items, "headers": map[string]string{"Referrer-Policy": "same-origin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func makeHeaderSiteConfig(t *testing.T, headers map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"v": 1, "headers": headers})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func requireSiteConfigIssues(t *testing.T, got EffectiveSiteConfig, want ...SiteConfigIssue) {
	t.Helper()
	if !slices.Equal(got.Issues, want) {
		t.Fatalf("issues = %+v, want %+v", got.Issues, want)
	}
}

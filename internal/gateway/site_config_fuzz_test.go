package gateway

import "testing"

func FuzzEvaluateSiteConfig(f *testing.F) {
	for _, seed := range []string{
		"",
		"\xff\x00",
		"\xef\xbb\xbf{}",
		`{"v":1}`,
		`{"v":1,"fallback":[{"prefix":"@","file":"index.html"}],"headers":{"Content-Security-Policy":"default-src 'none'","Strict-Transport-Security":"max-age=1","Referrer-Policy":"no-referrer","Permissions-Policy":"camera=()"}}`,
		`{"v":1,"fallback":[0, {"prefix":"content/","file":"index.html"}]}`,
		`{"v":1,"headers":{"Referrer-Policy":"no-referrer","referrer-policy":"same-origin"}}`,
		`{"v":1,"future":{"a":0,"\u0061":1}}`,
		`{"v":1,"future":[[[[[[[[0]]]]]]]]}`,
	} {
		f.Add([]byte(seed))
	}
	paths := listedSiteConfigTestMap()
	f.Fuzz(func(t *testing.T, raw []byte) {
		got := EvaluateSiteConfig(raw, paths)
		if !got.Listed || len(got.Fallbacks) > 64 || len(got.Headers) > 4 {
			t.Fatalf("unexpected listing or output size: listed=%t, fallbacks=%d, headers=%d", got.Listed, len(got.Fallbacks), len(got.Headers))
		}
		if !got.Applied && (len(got.Fallbacks)+len(got.Headers)+len(got.DroppedHeaders) != 0 || len(got.Issues) != 1) {
			t.Fatal("invalid config must have exactly one issue and no effective rules")
		}
	})
}

package api

import (
	"go/parser"
	"go/token"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/counters"
)

func TestFeedReadAnswersTheCORSPreflight(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	req, _ := http.NewRequest(http.MethodOptions, f.ts.URL+"/f/anything", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("preflight = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("allow-origin = %q", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "GET") {
		t.Fatalf("allow-methods = %q", got)
	}
	headers := strings.ToLower(resp.Header.Get("Access-Control-Allow-Headers"))
	for _, want := range []string{"x-anvil-capability", "last-event-id"} {
		if !strings.Contains(headers, want) {
			t.Fatalf("allow-headers %q lacks %s", headers, want)
		}
	}
}

func TestFeedRoutesAnswerDisabledWhenFeedsAreOff(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil) // feeds never switched on
	f := &feedRig{q}
	_, _, owner := newKeyWallet(t)
	out, code := authPost(t, owner, f.ts.URL+"/feeds/create", map[string]any{})
	if code != http.StatusNotFound || !strings.Contains(asJSON(out), "ERR_FEEDS_DISABLED") {
		t.Fatalf("create with feeds off = %d %v", code, out)
	}
	ans := f.read(t, "abc", "secret", "")
	if ans.code != http.StatusNotFound || !strings.Contains(string(ans.body), "ERR_FEEDS_DISABLED") {
		t.Fatalf("read with feeds off = %d %s", ans.code, ans.body)
	}
}

func asJSON(m map[string]any) string {
	var b strings.Builder
	for k, v := range m {
		b.WriteString(k)
		b.WriteString("=")
		if s, ok := v.(string); ok {
			b.WriteString(s)
		}
		b.WriteString(";")
	}
	return b.String()
}

func TestQueuesRegistryEntryReportsFeeds(t *testing.T) {
	var srv *Server
	f := newFeedRigWith(t, capbox.FeedOptions{}, func(s *Server) { srv = s })
	_ = f
	raw := manifestServices(t, srv)["queues"]
	if raw == nil {
		t.Fatal("no queues entry in the manifest")
	}
	text := strings.ToLower(asJSONDeep(raw))
	if !strings.Contains(text, "feeds") || !strings.Contains(text, "/f/{id}") {
		t.Fatalf("queues entry does not report feeds: %v", raw)
	}
}

func asJSONDeep(v any) string {
	switch x := v.(type) {
	case map[string]any:
		var b strings.Builder
		for k, e := range x {
			b.WriteString(k + "=" + asJSONDeep(e) + ";")
		}
		return b.String()
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return ""
}

func TestFeedCountersCountAndOnlyRefusalsAreOperatorOnly(t *testing.T) {
	f := newFeedRig(t, capbox.FeedOptions{})
	_, _, owner := newKeyWallet(t)
	id := f.createFeed(t, owner, nil)
	_, secret := f.issue(t, owner, id)
	before := counters.Default.Operator().Families
	f.post(t, owner, id, "c1")
	if a := f.read(t, id, secret, ""); a.code != http.StatusOK {
		t.Fatalf("read = %d", a.code)
	}
	f.read(t, id, "wrong", "")
	after := counters.Default.Operator().Families
	for name, want := range map[string]uint64{"feed_posts_stored": 1, "feed_reads_served": 1, "feed_reads_refused": 1} {
		if got := after[name].Total - before[name].Total; got != want {
			t.Fatalf("%s moved by %d, want %d", name, got, want)
		}
	}
	if !after["feed_posts_stored"].Public || !after["feed_reads_served"].Public || after["feed_reads_refused"].Public {
		t.Fatalf("public flags wrong: %+v", after)
	}
	public := counters.Default.Public().Totals
	if _, ok := public["feed_posts_stored"]; !ok {
		t.Fatal("feed_posts_stored missing from the public view")
	}
	if _, ok := public["feed_reads_refused"]; ok {
		t.Fatal("the refusal counter is in the public view")
	}
}

// Feed code never imports a package that could carry a post to another node.
func TestFeedFilesImportNoForwardingPackage(t *testing.T) {
	banned := []string{"/internal/gossip", "/internal/mesh", "/internal/overlay", "/internal/envelope", "/internal/logaddr"}
	for _, pattern := range []string{"feed*.go", "../capbox/feed*.go"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatalf("glob %s: %v %v", pattern, files, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range parsed.Imports {
				for _, b := range banned {
					if strings.Contains(imp.Path.Value, b) {
						t.Errorf("%s imports %s", file, imp.Path.Value)
					}
				}
			}
		}
	}
}

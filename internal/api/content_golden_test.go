package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// The /content route's every form, answered by a node with no content
// serving switch, recorded in testdata/content_all_golden.json. The switch's
// default ("all") must keep every one of these answers byte for byte:
// status, every header and the body. Set ANVIL_UPDATE_CONTENT_GOLDEN=1 to
// record the file again; a change that keeps "all" unchanged never needs to.
const contentGoldenFile = "testdata/content_all_golden.json"

type contentGoldenReply struct {
	Name   string              `json:"name"`
	Method string              `json:"method"`
	Path   string              `json:"path"`
	Status int                 `json:"status"`
	Header map[string][]string `json:"header"`
	Body   string              `json:"body"`
}

// goldenRaw is the content server's P2P fetch over a fixed set of
// transactions, matched on txid regardless of case.
type goldenRaw map[string]string // lower-case txid -> raw hex

func (g goldenRaw) FetchRawTx(txid string) (string, error) {
	if raw, ok := g[strings.ToLower(txid)]; ok {
		return raw, nil
	}
	return "", errors.New("not in the test set")
}

// goldenVersions resolves fixed origins in the resolver's contract: seq 0 is
// the origin, -1 the last.
type goldenVersions struct {
	versions map[string][]string
	content  map[string]string // location -> effective content outpoint
	stable   map[string]bool
}

func (g goldenVersions) ResolveVersion(origin string, seq int) (string, string, bool, error) {
	l, err := g.ResolveVersionAt(origin, seq)
	return l.Outpoint, l.ContentOutpoint, l.Pending, err
}

func (g goldenVersions) ResolveVersionAt(locator string, rel int) (content.VersionLocation, error) {
	for origin, versions := range g.versions {
		start := -1
		for i, version := range versions {
			if version == locator {
				start = i
				break
			}
		}
		if start < 0 {
			continue
		}
		seq := start + rel
		if rel == -1 {
			seq = len(versions) - 1
		}
		if seq < start || seq >= len(versions) {
			return content.VersionLocation{}, content.ErrNoVersion
		}
		at := versions[seq]
		contentAt := g.content[at]
		if contentAt == "" {
			contentAt = at
		}
		return content.VersionLocation{
			Origin: origin, Outpoint: at, ContentOutpoint: contentAt, Seq: seq,
			Pending: !g.stable[at], Immutable: g.stable[at],
		}, nil
	}
	return content.VersionLocation{}, content.ErrNotTracked
}

// goldenPush is one minimal script push of data.
func goldenPush(data []byte) []byte {
	switch n := len(data); {
	case n <= 75:
		return append([]byte{byte(n)}, data...)
	default:
		return append([]byte{0x4c, byte(n)}, data...)
	}
}

// goldenOrd is a BRC-160 envelope of contentType and body ahead of a
// P2PKH-shaped lock.
func goldenOrd(contentType, body string) []byte {
	s := []byte{0x00, 0x63} // OP_FALSE OP_IF
	s = append(s, goldenPush([]byte("ord"))...)
	s = append(s, 0x51) // OP_1: content type
	s = append(s, goldenPush([]byte(contentType))...)
	s = append(s, 0x00) // OP_0: body
	s = append(s, goldenPush([]byte(body))...)
	s = append(s, 0x68) // OP_ENDIF
	return append(s, goldenLock...)
}

var goldenLock = []byte{0x76, 0xa9, 0x14, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 0x88, 0xac}

// goldenTx is a version-1 transaction with no inputs and one 1-sat output
// per script; txid is its double SHA-256, byte-reversed.
func goldenTx(scripts ...[]byte) (txid, rawHex string) {
	raw := []byte{1, 0, 0, 0, 0, byte(len(scripts))}
	for _, s := range scripts {
		raw = append(raw, 1, 0, 0, 0, 0, 0, 0, 0, byte(len(s)))
		raw = append(raw, s...)
	}
	raw = append(raw, 0, 0, 0, 0)
	first := sha256.Sum256(raw)
	h := sha256.Sum256(first[:])
	for i, j := 0, len(h)-1; i < j; i, j = i+1, j-1 {
		h[i], h[j] = h[j], h[i]
	}
	return hex.EncodeToString(h[:]), hex.EncodeToString(raw)
}

// contentGoldenNode is a node over goldenRaw, its outside provider list a
// stub that has nothing, so a transaction outside the set fails the same
// way on every run without the real network.
func contentGoldenNode(t *testing.T, raw content.TxSource, tokenGate bool) *Server {
	t.Helper()
	hs, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hs.Close() })
	ps, err := spv.NewProofStore(filepath.Join(t.TempDir(), "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	es, err := envelope.NewStore(filepath.Join(t.TempDir(), "envelopes"), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { es.Close() })
	none := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(none.Close)
	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: none.URL}, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es, Validator: spv.NewValidator(hs),
		Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, quietLog),
		AuthToken:   "test-token", Logger: quietLog, P2PTxSource: raw, Providers: providers,
	})
	if tokenGate {
		srv.tokenGate = NewTokenGate(NewTopicMonetizationResolver(es), true)
		rebuildRoutes(srv)
	}
	return srv
}

// contentGoldenSet is the fixed transactions: a has a text inscription at
// output 0, an HTML one referencing b at 1, and a plain lock at 2; b has a
// B:// file at 0; directory is an ORDFS map pointing at a's HTML output.
func contentGoldenSet() (a, b, directory string, raw goldenRaw) {
	b, bHex := goldenTx(append([]byte{0x6a}, append(append(append(
		goldenPush([]byte("19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut")),
		goldenPush([]byte("b-file-bytes"))...),
		goldenPush([]byte("image/png"))...),
		goldenPush([]byte("binary"))...)...))
	a, aHex := goldenTx(
		goldenOrd("text/plain", "hello"),
		goldenOrd("text/html", `<html><img src="/content/`+b+`_0"></html>`),
		goldenLock,
	)
	directory, directoryHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+a+`_1"}`))
	return a, b, directory, goldenRaw{a: aHex, b: bHex, directory: directoryHex}
}

type contentGoldenCase struct{ name, method, path string }

// contentGoldenCases is every /content form, valid and not.
func contentGoldenCases(a, b, directory string, versioned bool) []contentGoldenCase {
	unknown := strings.Repeat("ab", 32)
	nonHex := strings.Repeat("zz", 32)
	cases := []contentGoldenCase{
		{"plain text", "GET", "/content/" + a + "_0"},
		{"head", "HEAD", "/content/" + a + "_0"},
		{"txid only", "GET", "/content/" + a},
		{"upper-case txid", "GET", "/content/" + strings.ToUpper(a) + "_0"},
		{"html", "GET", "/content/" + a + "_1"},
		{"leading zero vout", "GET", "/content/" + a + "_01"},
		{"signed vout", "GET", "/content/" + a + "_+0"},
		{"b protocol", "GET", "/content/" + b + "_0"},
		{"no inscription", "GET", "/content/" + a + "_2"},
		{"vout out of range", "GET", "/content/" + a + "_3"},
		{"negative vout", "GET", "/content/" + a + "_-1"},
		{"non-numeric vout", "GET", "/content/" + a + "_x"},
		{"second underscore", "GET", "/content/" + a + "_0_1"},
		{"escaped underscore", "GET", "/content/" + a + "%5F0"},
		{"short txid", "GET", "/content/abc_0"},
		{"unknown txid", "GET", "/content/" + unknown + "_0"},
		{"non-hex txid", "GET", "/content/" + nonHex + "_0"},
		{"unrelated query", "GET", "/content/" + a + "_0?other=1"},
		{"bad seq query", "GET", "/content/" + a + "_0?seq=x"},
		{"empty seq query", "GET", "/content/" + a + "_0?seq="},
		{"seq below -1", "GET", "/content/" + a + "_0?seq=-2"},
		{"bad path seq", "GET", "/content/" + a + "_0:x"},
		{"path seq and query seq", "GET", "/content/" + a + "_0:0?seq=0"},
		{"seq on a bad origin", "GET", "/content/xyz_0?seq=0"},
		{"seq on a negative vout", "GET", "/content/" + a + "_-1?seq=0"},
		{"signed seq query", "GET", "/content/" + a + "_0?seq=+1"},
		{"negative zero seq query", "GET", "/content/" + a + "_0?seq=-0"},
		{"signed path seq", "GET", "/content/" + a + "_0:+1"},
		{"vout above uint32", "GET", "/content/" + a + "_4294967296"},
		{"query seq above uint32", "GET", "/content/" + a + "_0?seq=4294967296"},
		{"path seq above uint32", "GET", "/content/" + a + "_0:4294967296"},
		{"map plain redirect", "GET", "/content/" + directory + "_0"},
		{"map plain raw", "GET", "/content/" + directory + "_0?raw"},
	}
	if versioned {
		for _, c := range []contentGoldenCase{
			{"map latest query redirect", "GET", "/content/" + directory + "_0?seq=-1"},
			{"map latest query raw", "GET", "/content/" + directory + "_0?seq=-1&raw"},
			{"map explicit query redirect", "GET", "/content/" + directory + "_0?seq=0"},
			{"map explicit query raw", "GET", "/content/" + directory + "_0?seq=0&raw"},
			{"map path sequence redirect", "GET", "/content/" + directory + "_0:0"},
			{"map path sequence raw", "GET", "/content/" + directory + "_0:0?raw"},
		} {
			cases = append(cases, c)
		}
	}
	for _, q := range []string{"?seq=0", "?seq=1", "?seq=2", "?seq=-1", "?seq=3"} {
		cases = append(cases, contentGoldenCase{"origin " + q, "GET", "/content/" + a + "_0" + q})
	}
	for _, p := range []string{a + "_0:0", a + "_0:-1", a + "_1:1", a + "_1:0", a + ":0", strings.ToUpper(a) + "_0:0", b + "_0:0"} {
		cases = append(cases, contentGoldenCase{"path seq " + p, "GET", "/content/" + p})
	}
	cases = append(cases,
		contentGoldenCase{"untracked seq", "GET", "/content/" + b + "_0?seq=0"},
		contentGoldenCase{"unknown seq", "GET", "/content/" + unknown + "_0?seq=-1"},
		contentGoldenCase{"head seq", "HEAD", "/content/" + a + "_0?seq=-1"},
	)
	return cases
}

func contentGoldenRun(t *testing.T, wire func(*Server)) []contentGoldenReply {
	t.Helper()
	a, b, directory, raw := contentGoldenSet()
	var out []contentGoldenReply
	for _, node := range []struct {
		name                string
		versions, tokenGate bool
	}{{"plain", false, false}, {"versions", true, false}, {"token gate", false, true}, {"versions and token gate", true, true}} {
		srv := contentGoldenNode(t, raw, node.tokenGate)
		if wire != nil {
			wire(srv)
		}
		if node.versions {
			srv.ContentServer().SetVersions(goldenVersions{
				versions: map[string][]string{
					a + "_0": {a + "_0", a + "_1", a + "_2"}, directory + "_0": {directory + "_0"},
				},
				content: map[string]string{a + "_2": a + "_1"},
				stable:  map[string]bool{a + "_0": true, directory + "_0": true},
			}, 30*time.Second)
		}
		for _, c := range contentGoldenCases(a, b, directory, node.versions) {
			req := httptest.NewRequest(c.method, c.path, nil)
			req.Host = "localhost"
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			out = append(out, contentGoldenReply{
				Name: node.name + ": " + c.name, Method: c.method, Path: c.path,
				Status: rec.Code, Header: rec.Header(), Body: rec.Body.String(),
			})
		}
	}
	return out
}

// TestContentAllGolden: every /content form answers exactly as recorded.
func TestContentAllGolden(t *testing.T) {
	assertContentAllGolden(t, contentGoldenRun(t, nil))
}

// TestContentExplicitAllGolden exercises the production content-serving wire
// path after TOML explicitly selects the public all mode.
func TestContentExplicitAllGolden(t *testing.T) {
	cfg, err := config.Parse([]byte("[content]\nserve = \"all\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	assertContentAllGolden(t, contentGoldenRun(t, func(srv *Server) {
		srv.WireContentServe(context.Background(), cfg, quietLog, nil)
	}))
}

func assertContentAllGolden(t *testing.T, got []contentGoldenReply) {
	t.Helper()
	if os.Getenv("ANVIL_UPDATE_CONTENT_GOLDEN") == "1" {
		// One reply per line, so a change to any one reply is one line.
		lines := make([]string, 0, len(got))
		for _, reply := range got {
			line, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(line))
		}
		data := "[\n" + strings.Join(lines, ",\n") + "\n]\n"
		if err := os.WriteFile(contentGoldenFile, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded %d replies", len(got))
		return
	}
	data, err := os.ReadFile(contentGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	var want []contentGoldenReply
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d replies, recorded %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if len(g.Header) == 0 {
			g.Header = nil
		}
		if len(w.Header) == 0 {
			w.Header = nil
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s %s:\n got %d %v %q\nwant %d %v %q", w.Name, w.Path, g.Status, g.Header, g.Body, w.Status, w.Header, w.Body)
		}
	}
}

// TestContentAllAddsNoStatusField: with no switch set, /status and /stats
// carry no content-serving field.
func TestContentAllAddsNoStatusField(t *testing.T) {
	_, _, _, raw := contentGoldenSet()
	srv := contentGoldenNode(t, raw, false)
	for _, path := range []string{"/status", "/stats"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if _, ok := body["content"]; ok {
			t.Fatalf("%s carries a content field: %s", path, rec.Body.String())
		}
	}
}

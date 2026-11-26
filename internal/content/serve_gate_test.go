package content

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gateIndex is a ScopeIndex over fixed sets.
type gateIndex struct {
	outpoints map[string]bool
	origins   map[string]bool
}

func (g *gateIndex) Has(outpoint string) bool     { return g.outpoints[outpoint] }
func (g *gateIndex) HasOrigin(origin string) bool { return g.origins[origin] }
func (g *gateIndex) Status() IndexStatus          { return IndexStatus{Warm: true} }

// gateSource is a TxSource over fixed transactions that counts fetches.
type gateSource struct {
	txs   map[string]string
	calls atomic.Int64
}

func (g *gateSource) FetchRawTx(txid string) (string, error) {
	g.calls.Add(1)
	if h, ok := g.txs[txid]; ok {
		return h, nil
	}
	return "", errors.New("unknown transaction")
}

// countedVersions counts the lookups a VersionResolver answers.
type countedVersions struct {
	VersionResolver
	calls atomic.Int64
}

func (c *countedVersions) ResolveVersionAt(locator string, seq int) (VersionLocation, error) {
	c.calls.Add(1)
	return c.VersionResolver.ResolveVersionAt(locator, seq)
}

// gateNode is a content server over raw transactions, behind the route the
// API registers, with no outside source.
type gateNode struct {
	s   *Server
	src *gateSource
	mux *http.ServeMux
}

func newGateNode(t *testing.T, raws ...[]byte) *gateNode {
	t.Helper()
	none := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(none.Close)
	n := &gateNode{src: &gateSource{txs: map[string]string{}}, mux: http.NewServeMux()}
	for _, raw := range raws {
		n.src.txs[realTxid(raw)] = hex.EncodeToString(raw)
	}
	n.s = NewServer(none.URL, n.src, nil, nil)
	n.mux.HandleFunc("GET /content/{origin}", n.s.ServeContent)
	return n
}

func (n *gateNode) get(path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	n.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// gateTxs: a's outputs 0 and 1 are inscribed "v0" and "v1" and 2 is a plain
// lock; plain has two plain locks; c has one inscription.
func gateTxs(t *testing.T) (a, plain, c []byte) {
	t.Helper()
	lock := func(body string) []byte {
		return envScript(t, hdr, "51", push([]byte("text/plain")), "00", push([]byte(body)), "68", p2pk)
	}
	return buildTestTx([][]byte{lock("v0"), lock("v1"), envScript(t, p2pk)}),
		buildTestTx([][]byte{envScript(t, p2pk), envScript(t, p2pk)}),
		buildTestTx([][]byte{lock("c")})
}

func notInscribed(vout string) string {
	return "parse inscription: no inscription found in output " + vout + "\n"
}

var notTracked = ErrNotTracked.Error() + "\n"

func sameReply(t *testing.T, what string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || got.Body.String() != want.Body.String() || !reflect.DeepEqual(got.Header(), want.Header()) {
		t.Fatalf("%s: got %d %v %q, want %d %v %q", what, got.Code, got.Header(), got.Body.String(), want.Code, want.Header(), want.Body.String())
	}
}

// "off" answers every form of the route with the 404 it gives content it
// cannot find, before any cache, fetch or version lookup.
func TestServeOffRefusesEveryForm(t *testing.T) {
	a, _, _ := gateTxs(t)
	n := newGateNode(t, a)
	txid := realTxid(a)
	versions := &countedVersions{VersionResolver: &fakeVersions{versions: map[string][]string{txid + "_0": {txid + "_0", txid + "_1"}}}}
	n.s.SetVersions(versions, time.Minute)
	if rec := n.get("/content/" + txid + "_0"); rec.Code != http.StatusOK || rec.Body.String() != "v0" {
		t.Fatalf("before the switch: %d %q", rec.Code, rec.Body.String())
	}

	n.s.SetServePolicy(ServeOff, nil)
	fetches, lookups := n.src.calls.Load(), versions.calls.Load()
	for path, want := range map[string]string{
		"/content/" + txid:               notInscribed("0"),
		"/content/" + txid + "_0":        notInscribed("0"), // cached: refused all the same
		"/content/" + txid + "_1":        notInscribed("1"),
		"/content/" + txid + "_2":        notInscribed("2"),
		"/content/" + txid + "_0?seq=0":  notTracked,
		"/content/" + txid + "_0?seq=-1": notTracked,
		"/content/" + txid + "?seq=-1":   notTracked,
		"/content/" + txid + "_0:1":      notTracked,
		"/content/" + txid + "_0:-1":     notTracked,
	} {
		if rec := n.get(path); rec.Code != http.StatusNotFound || rec.Body.String() != want {
			t.Fatalf("%s: %d %q, want 404 %q", path, rec.Code, rec.Body.String(), want)
		}
	}
	if n.src.calls.Load() != fetches || versions.calls.Load() != lookups {
		t.Fatal("off mode fetched or looked up a version")
	}
	if got := n.s.ServeStatus(); !reflect.DeepEqual(got, map[string]interface{}{"serve": "off", "refused": int64(9)}) {
		t.Fatalf("status %v", got)
	}
}

// A scoped refusal is, byte for byte, the answer for an outpoint whose
// transaction has no inscription there, on a scoped node and on a default
// one, and costs no fetch.
func TestScopedRefusalIsTheNotFoundAnswer(t *testing.T) {
	a, plain, c := gateTxs(t)
	all := newGateNode(t, a, plain, c)
	n := newGateNode(t, a, plain, c)
	at, pt, ct := realTxid(a), realTxid(plain), realTxid(c)
	n.s.SetServePolicy(ServeScoped, &gateIndex{outpoints: map[string]bool{at + "_0": true, pt + "_0": true}})

	if rec := n.get("/content/" + at + "_0"); rec.Code != http.StatusOK || rec.Body.String() != "v0" {
		t.Fatalf("in scope: %d %q", rec.Code, rec.Body.String())
	}
	notFound := n.get("/content/" + pt + "_0")
	if notFound.Code != http.StatusNotFound || notFound.Body.String() != notInscribed("0") {
		t.Fatalf("not found: %d %q", notFound.Code, notFound.Body.String())
	}
	sameReply(t, "a default node's not-found", all.get("/content/"+pt+"_0"), notFound)
	fetches := n.src.calls.Load()
	sameReply(t, "refused c_0", n.get("/content/"+ct+"_0"), notFound)
	sameReply(t, "refused c", n.get("/content/"+ct), notFound)
	sameReply(t, "refused a_1", n.get("/content/"+at+"_1"), all.get("/content/"+pt+"_1"))
	if n.src.calls.Load() != fetches {
		t.Fatal("a refused request fetched")
	}
	if got := n.s.ServeStatus()["refused"]; got != int64(3) {
		t.Fatalf("refused %v, want 3", got)
	}
}

// The gate normalizes the outpoint exactly as the sequence forms do and
// serves the outpoint it checked; what is not an outpoint is a 400.
func TestScopedGateChecksTheOutpointItServes(t *testing.T) {
	a, _, _ := gateTxs(t)
	n := newGateNode(t, a)
	txid := realTxid(a)
	upper := strings.ToUpper(txid)
	n.s.SetServePolicy(ServeScoped, &gateIndex{outpoints: map[string]bool{txid + "_1": true}})
	if rec := n.get("/content/" + upper + "_01"); rec.Code != http.StatusOK || rec.Body.String() != "v1" {
		t.Fatalf("%s_01: %d %q", upper, rec.Code, rec.Body.String())
	}
	if rec := n.get("/content/" + upper + "_0"); rec.Code != http.StatusNotFound || rec.Body.String() != notInscribed("0") {
		t.Fatalf("%s_0: %d %q", upper, rec.Code, rec.Body.String())
	}
	for _, bad := range []string{txid + "_+1", txid + "_-1", txid + "_4294967296", txid + "_1x", strings.Repeat("g", 64) + "_1"} {
		if rec := n.get("/content/" + bad); rec.Code != http.StatusBadRequest || rec.Body.String() != "invalid txid\n" {
			t.Fatalf("%s: %d %q", bad, rec.Code, rec.Body.String())
		}
	}
	if got := n.s.ServeStatus()["refused"]; got != int64(1) {
		t.Fatalf("refused %v, want 1", got)
	}
}

// A scoped node's sequence forms serve every version of an allowed origin
// from any locator in its chain, any version whose content is itself in
// scope, and nothing else; a lookup's error reaches only a caller asking
// about an origin or outpoint the node serves.
func TestScopedSequenceForms(t *testing.T) {
	a, _, _ := gateTxs(t)
	n := newGateNode(t, a)
	txid := realTxid(a)
	origin, v1 := txid+"_0", txid+"_1"
	fake := &fakeVersions{versions: map[string][]string{origin: {origin, v1}}}
	n.s.SetVersions(fake, time.Minute)
	type want struct {
		code int
		body string
	}
	check := func(idx *gateIndex, cases map[string]want) {
		t.Helper()
		n.s.SetServePolicy(ServeScoped, idx)
		for path, w := range cases {
			if rec := n.get(path); rec.Code != w.code || rec.Body.String() != w.body {
				t.Fatalf("%v %s: %d %q, want %d %q", idx, path, rec.Code, rec.Body.String(), w.code, w.body)
			}
		}
	}
	untracked := strings.Repeat("ab", 32) + "_0"
	noVersion := ErrNoVersion.Error() + "\n"
	check(&gateIndex{origins: map[string]bool{origin: true}}, map[string]want{
		"/content/" + origin + "?seq=-1": {200, "v1"},
		"/content/" + origin + "?seq=0":  {200, "v0"},
		"/content/" + txid + ":1":        {200, "v1"},
		"/content/" + v1 + ":0":          {200, "v1"}, // a later locator, not itself indexed
		"/content/" + origin + "?seq=5":  {404, noVersion},
		"/content/" + v1 + ":5":          {404, notTracked},
		"/content/" + untracked + ":0":   {404, notTracked},
	})
	if got := n.s.ServeStatus()["refused"]; got != int64(2) {
		t.Fatalf("refused %v, want 2", got)
	}
	check(&gateIndex{outpoints: map[string]bool{v1: true}}, map[string]want{
		"/content/" + origin + "?seq=-1": {200, "v1"}, // its content is in scope
		"/content/" + origin + "?seq=0":  {404, notTracked},
		"/content/" + origin + "?seq=5":  {404, notTracked},
		"/content/" + v1 + ":5":          {404, noVersion},
	})
	check(&gateIndex{}, map[string]want{
		"/content/" + origin + "?seq=-1": {404, notTracked},
		"/content/" + v1 + ":0":          {404, notTracked},
	})
	fake.err = errors.New("store unavailable")
	check(&gateIndex{origins: map[string]bool{origin: true}}, map[string]want{
		"/content/" + origin + "?seq=-1":    {502, "version lookup failed\n"},
		"/content/" + untracked + "?seq=-1": {404, notTracked},
	})
}

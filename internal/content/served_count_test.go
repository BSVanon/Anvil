package content

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

func contentBytes() uint64 {
	return counters.Default.Operator().Families[counters.ContentBytesServed].Total
}

func serveMethod(s *Server, method, origin, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/content/"+origin+query, nil)
	req.SetPathValue("origin", origin)
	rec := httptest.NewRecorder()
	s.ServeContent(rec, req)
	return rec
}

// Content bytes are the bytes written to a GET. HEAD is not served a body,
// so it counts nothing, on the plain route and on the versioned (?seq) one.
func TestContentBytesCountGetOnlyNotHead(t *testing.T) {
	txid, raw := versionedTx(t)
	origin := txid + "_0"
	s := NewServer("", &fakeTxSource{rawHex: raw}, nil, nil)
	s.SetVersions(&fakeVersions{versions: map[string][]string{origin: {origin, txid + "_1"}}}, time.Minute)

	for _, route := range []struct{ name, query string }{{"plain", ""}, {"versioned", "?seq=0"}} {
		before := contentBytes()
		rec := serveMethod(s, http.MethodGet, origin, route.query)
		if rec.Code != http.StatusOK || rec.Body.String() != "v0" {
			t.Fatalf("%s GET = %d %q", route.name, rec.Code, rec.Body.String())
		}
		if got := contentBytes() - before; got != 2 {
			t.Fatalf("%s GET counted %d bytes, want 2", route.name, got)
		}
		before = contentBytes()
		if rec := serveMethod(s, http.MethodHead, origin, route.query); rec.Code != http.StatusOK {
			t.Fatalf("%s HEAD = %d", route.name, rec.Code)
		}
		if got := contentBytes() - before; got != 0 {
			t.Fatalf("%s HEAD counted %d bytes, want 0", route.name, got)
		}
	}
	// The cached path serves the same way.
	before := contentBytes()
	serveMethod(s, http.MethodGet, origin, "")
	if got := contentBytes() - before; got != 2 {
		t.Fatalf("cached GET counted %d bytes, want 2", got)
	}

	// An error body is not content.
	before = contentBytes()
	if rec := serveMethod(s, http.MethodGet, "invalidtxid_0", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid origin = %d", rec.Code)
	}
	if got := contentBytes() - before; got != 0 {
		t.Fatalf("an error response counted %d bytes", got)
	}
}

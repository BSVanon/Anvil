package routeguard

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestReadBodyWithPrefix_DeclaredOverTheExtendedCapReservesNothing: once a
// body's prefix selects the extended route, a declared length that route
// cannot take whole is refused with *http.MaxBytesError at once, holding no
// reservation for the declared length. A body within the extended cap, and
// one whose prefix does not match, read as before.
func TestReadBodyWithPrefix_DeclaredOverTheExtendedCapReservesNothing(t *testing.T) {
	g := New(1<<30, 1, 1, testWait)
	route := Route{MaxBody: 8000, Expansion: 4, ReadTimeout: 5 * time.Second}
	extended := Route{MaxBody: 7000, Expansion: 4, BEEFParse: true, ReadTimeout: 5 * time.Second}
	prefix := []byte("--b\r\nPAY")
	results := make(chan bodyResult, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tk, err := g.Begin(w, r, false)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			results <- bodyResult{err: err}
			return
		}
		defer tk.Close()
		body, err := tk.ReadBodyWithPrefix(w, r, route, extended, prefix)
		results <- bodyResult{body: body, err: err, held: tk.Reserved()}
		if err != nil {
			code, _ := BodyStatus(err, "")
			w.WriteHeader(code)
		}
	}))
	t.Cleanup(srv.Close)
	post := func(body []byte) bodyResult {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, io.NopCloser(bytes.NewReader(body)))
		req.ContentLength = int64(len(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return <-results
	}
	form := func(n int) []byte { return append(append([]byte{}, prefix...), make([]byte, n-len(prefix))...) }

	res := post(form(7500))
	var tooLarge *http.MaxBytesError
	if !errors.As(res.err, &tooLarge) || tooLarge.Limit != extended.MaxBody {
		t.Fatalf("a declared 7500-byte form over the 7000-byte extended cap: %v, want *http.MaxBytesError at 7000", res.err)
	}
	if res.held != 0 {
		t.Fatalf("it held %d bytes; want none reserved for its declared length", res.held)
	}
	if res = post(form(6000)); res.err != nil || len(res.body) != 6000 {
		t.Fatalf("a 6000-byte form within the extended cap: %d bytes, %v", len(res.body), res.err)
	}
	if want, _ := extended.Reservation(6000); res.held != want {
		t.Fatalf("held %d for a 6000-byte form, want %d", res.held, want)
	}
	if res = post(make([]byte, 7500)); res.err != nil || len(res.body) != 7500 {
		t.Fatalf("a 7500-byte body whose prefix does not match keeps the route's cap: %d bytes, %v", len(res.body), res.err)
	}
}

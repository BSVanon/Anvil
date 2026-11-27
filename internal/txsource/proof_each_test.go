package txsource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Helpers here are named for this file alone, so they never collide with
// providers_test.go's.

func eachFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// eachStub answers every proof request with code and body, counting them.
type eachStub struct {
	*httptest.Server
	hits atomic.Int32
}

func newEachStub(t *testing.T, code int, body string) *eachStub {
	t.Helper()
	s := &eachStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func eachProviders(t *testing.T, o URLOverrides) *Providers {
	t.Helper()
	p, err := NewProviders(DefaultOrder, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestFetchProofEach_TriesInOrderUntilAccepted: each well-formed proof goes
// to try in the configured order; a rejected one moves on to the next
// provider, and the first accepted one ends the search, so no later
// provider is asked.
func TestFetchProofEach_TriesInOrderUntilAccepted(t *testing.T) {
	txid := eachFixture(t, "txid.txt")
	woc := newEachStub(t, http.StatusOK, eachFixture(t, "whatsonchain_proof.json"))
	bb := newEachStub(t, http.StatusOK, eachFixture(t, "bananablocks_proof.json"))
	bt := newEachStub(t, http.StatusOK, eachFixture(t, "bitails_proof.json"))
	p := eachProviders(t, URLOverrides{WhatsOnChain: woc.URL, BananaBlocks: bb.URL, Bitails: bt.URL})

	var seen []string
	err := p.FetchProofEach(context.Background(), txid, func(pr Proof) error {
		seen = append(seen, pr.Source)
		if pr.Source == WhatsOnChain {
			return errors.New("root does not match")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FetchProofEach: %v", err)
	}
	if strings.Join(seen, ",") != "whatsonchain,bananablocks" {
		t.Fatalf("try saw %v, want whatsonchain then bananablocks", seen)
	}
	if bt.hits.Load() != 0 {
		t.Fatalf("Bitails asked %d time(s) after BananaBlocks' proof was accepted, want 0", bt.hits.Load())
	}
}

// TestFetchProofEach_ExhaustedNamesEachReason: with no proof accepted, the
// error wraps ErrMiss and names each provider with why it was passed over:
// try's own reason for a rejected proof, fixed words otherwise, and never
// the provider's reply.
func TestFetchProofEach_ExhaustedNamesEachReason(t *testing.T) {
	txid := eachFixture(t, "txid.txt")
	woc := newEachStub(t, http.StatusInternalServerError, "secret upstream detail")
	bb := newEachStub(t, http.StatusNotFound, "")
	bt := newEachStub(t, http.StatusOK, eachFixture(t, "bitails_proof.json"))
	p := eachProviders(t, URLOverrides{WhatsOnChain: woc.URL, BananaBlocks: bb.URL, Bitails: bt.URL})

	err := p.FetchProofEach(context.Background(), txid, func(Proof) error { return errors.New("height unresolved: test") })
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("error %v does not wrap ErrMiss", err)
	}
	for _, want := range []string{
		"whatsonchain: no usable reply",
		"bananablocks: has no proof for it",
		"bitails: height unresolved: test",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "secret upstream detail") {
		t.Fatalf("error %q quotes a provider's reply", err)
	}
	if woc.hits.Load() != 1 || bb.hits.Load() != 1 || bt.hits.Load() != 1 {
		t.Fatalf("requests: %d, %d, %d; want 1 each", woc.hits.Load(), bb.hits.Load(), bt.hits.Load())
	}

	// A 429 starts that provider's cool-down, and it is reported as skipped.
	limited := newEachStub(t, http.StatusTooManyRequests, "")
	p = eachProviders(t, URLOverrides{WhatsOnChain: limited.URL, BananaBlocks: bb.URL, Bitails: bt.URL})
	err = p.FetchProofEach(context.Background(), txid, func(Proof) error { return errors.New("rejected") })
	if err == nil || !strings.Contains(err.Error(), "whatsonchain: skipped") {
		t.Fatalf("error = %v, want WhatsOnChain reported as skipped after its 429", err)
	}
}

// TestFetchProofEach_RefusesBadInput: a nil Providers or an invalid txid is
// a miss with no request made; a nil try is an error.
func TestFetchProofEach_RefusesBadInput(t *testing.T) {
	var nilProviders *Providers
	if err := nilProviders.FetchProofEach(context.Background(), strings.Repeat("ab", 32), func(Proof) error { return nil }); !errors.Is(err, ErrMiss) {
		t.Fatalf("nil Providers: %v, want ErrMiss", err)
	}
	stub := newEachStub(t, http.StatusOK, eachFixture(t, "bitails_proof.json"))
	p := eachProviders(t, URLOverrides{WhatsOnChain: stub.URL, BananaBlocks: stub.URL, Bitails: stub.URL})
	if err := p.FetchProofEach(context.Background(), "../"+strings.Repeat("A", 61), func(Proof) error { return nil }); !errors.Is(err, ErrMiss) {
		t.Fatalf("invalid txid: %v, want ErrMiss", err)
	}
	if err := p.FetchProofEach(context.Background(), eachFixture(t, "txid.txt"), nil); err == nil {
		t.Fatal("nil try accepted")
	}
	if stub.hits.Load() != 0 {
		t.Fatalf("%d request(s) made for bad input, want 0", stub.hits.Load())
	}
}

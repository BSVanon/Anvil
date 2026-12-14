package gateway

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

type indexFetchResponse struct {
	body        []byte
	contentType string
	err         error
}

type indexFetcher struct {
	mu        sync.Mutex
	responses map[string]indexFetchResponse
	calls     map[string]int
	wait      <-chan struct{}
}

func (f *indexFetcher) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	outpoint := txid + "_" + strconv.Itoa(vout)
	f.mu.Lock()
	f.calls[outpoint]++
	response := f.responses[outpoint]
	wait := f.wait
	f.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return response.body, response.contentType, response.err
}

func (f *indexFetcher) callCount(outpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[outpoint]
}

func TestSiteMapIndexResolver(t *testing.T) {
	mapOut, index := testOutpoint(1600, 0), testOutpoint(1601, 0)
	cases := []struct {
		name     string
		response indexFetchResponse
		want     string
	}{
		{"index entry", indexFetchResponse{body: siteMapJSON(siteMapPair("index.html", index)), contentType: siteMapContentType}, index},
		{"not a map", indexFetchResponse{body: []byte("page"), contentType: "text/html"}, ""},
		{"invalid map", indexFetchResponse{body: []byte(`{"index.html":1}`), contentType: siteMapContentType}, ""},
		{"no index", indexFetchResponse{body: siteMapJSON(siteMapPair("page.html", index)), contentType: siteMapContentType}, ""},
		{"fetch error", indexFetchResponse{err: errors.New("unavailable")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := &indexFetcher{responses: map[string]indexFetchResponse{mapOut: tc.response}, calls: make(map[string]int)}
			got, ok := NewSiteMapIndexResolver(fetcher).IndexEntry(context.Background(), mapOut)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("IndexEntry() = %q, %t; want %q, %t", got, ok, tc.want, tc.want != "")
			}
		})
	}

	fetcher := &indexFetcher{calls: make(map[string]int)}
	if got, ok := NewSiteMapIndexResolver(fetcher).IndexEntry(context.Background(), "not-an-outpoint"); got != "" || ok || len(fetcher.calls) != 0 {
		t.Fatalf("invalid outpoint fetched or resolved: %q, %t, calls=%v", got, ok, fetcher.calls)
	}
}

func TestSiteMapIndexResolverCachesVerdictsAndNotFailures(t *testing.T) {
	mapOut, index, failed := testOutpoint(1610, 0), testOutpoint(1611, 0), testOutpoint(1612, 0)
	fetcher := &indexFetcher{responses: map[string]indexFetchResponse{
		mapOut: {body: siteMapJSON(siteMapPair("index.html", index)), contentType: siteMapContentType},
		failed: {err: errors.New("unavailable")},
	}, calls: make(map[string]int)}
	resolver := NewSiteMapIndexResolver(fetcher)
	for range 8 {
		if got, ok := resolver.IndexEntry(context.Background(), mapOut); !ok || got != index {
			t.Fatalf("cached map result = %q, %t", got, ok)
		}
	}
	if got := fetcher.callCount(mapOut); got != 1 {
		t.Fatalf("map fetched %d times, want 1", got)
	}
	for range 2 {
		if got, ok := resolver.IndexEntry(context.Background(), failed); got != "" || ok {
			t.Fatalf("failed fetch resolved: %q, %t", got, ok)
		}
	}
	if got := fetcher.callCount(failed); got != 2 {
		t.Fatalf("failed fetch retried %d times, want 2", got)
	}
}

func TestSiteMapIndexResolverHonorsCallerWaitBound(t *testing.T) {
	mapOut := testOutpoint(1620, 0)
	finished := make(chan struct{})
	fetcher := &indexFetcher{responses: map[string]indexFetchResponse{mapOut: {body: []byte("page"), contentType: "text/html"}}, calls: make(map[string]int), wait: finished}
	resolver := NewSiteMapIndexResolver(fetcher)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if got, ok := resolver.IndexEntry(ctx, mapOut); got != "" || ok {
		t.Fatalf("timed-out lookup resolved: %q, %t", got, ok)
	}
	close(finished)
}

type nilPointerFetcher struct{}

func (*nilPointerFetcher) Inscription(context.Context, string, int) ([]byte, string, error) {
	panic("a resolver without a fetcher must not fetch")
}

func TestSiteMapIndexResolverWithoutFetcherResolvesNothing(t *testing.T) {
	outpoint := testOutpoint(1300, 0)
	var typedNil *nilPointerFetcher
	for name, resolver := range map[string]*SiteMapIndexResolver{
		"nil":       NewSiteMapIndexResolver(nil),
		"typed nil": NewSiteMapIndexResolver(typedNil),
	} {
		if resolver != nil {
			t.Fatalf("%s fetcher: resolver = %#v, want nil", name, resolver)
		}
		if entry, ok := resolver.IndexEntry(context.Background(), outpoint); ok || entry != "" {
			t.Fatalf("%s fetcher: IndexEntry = %q, %v", name, entry, ok)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// TestRootGraphRemoteDoesNotFallBackOnServerErrorOrRateLimit pins the fallback: a root-form request refused with a
// 5xx or a 429 says the peer is failing, not that it holds no such graph, so
// the parent form is not tried and the failure is returned as it came.
func TestRootGraphRemoteDoesNotFallBackOnServerErrorOrRateLimit(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusRequestTimeout} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			root, mid, leaf := testOutpoint(1), testOutpoint(2), testOutpoint(3)
			inner := &statusRemote{status: status, failFor: leaf}
			remote := newRootGraphRemote(inner)
			for _, step := range []struct{ graph, out *transaction.Outpoint }{{nil, &root}, {&root, &mid}} {
				if _, err := remote.RequestNode(t.Context(), step.graph, step.out, true); err != nil {
					t.Fatal(err)
				}
			}
			before := inner.n
			_, err := remote.RequestNode(t.Context(), &mid, &leaf, true)
			if gaspHTTPStatus(err) != status {
				t.Fatalf("err = %v, want the %d returned as it came", err, status)
			}
			if got := inner.n - before; got != 1 {
				t.Fatalf("the failing peer was asked %d times, want 1 (no fallback)", got)
			}
		})
	}
}

type statusRemote struct {
	scriptedRemote
	status  int
	failFor transaction.Outpoint
	n       int
}

func (r *statusRemote) RequestNode(ctx2 context.Context, graphID, outpoint *transaction.Outpoint, m bool) (*gasp.Node, error) {
	r.n++
	if *outpoint == r.failFor {
		return nil, &util.HTTPError{StatusCode: r.status, Err: errors.New("peer failing")}
	}
	return r.scriptedRemote.RequestNode(ctx2, graphID, outpoint, m)
}

// oneItemPages makes the serving node answer the first page request with one
// item, so two roots arrive on two pages (the canonical cursor is a score, and
// a later page lists from it inclusively).
type oneItemPages struct{ inner *gaspPeerClient }

func (c oneItemPages) Do(request *http.Request) (*http.Response, error) {
	if request.Body != nil && (request.URL.Path == "/member/requestSyncResponse" || request.URL.Path == "/requestSyncResponse") {
		raw, _ := io.ReadAll(request.Body)
		if bytes.Contains(raw, []byte(`"since":0,`)) {
			raw = bytes.Replace(raw, []byte(`"limit":1000`), []byte(`"limit":1`), 1)
		}
		request.Body = io.NopCloser(bytes.NewReader(raw))
		request.ContentLength = int64(len(raw))
	}
	return c.inner.Do(request)
}

// The outpoint-to-root map is dropped between pages: with a map that holds one
// graph, a second page's graph is only served if the first page's entries are
// gone. Two depth-3 roots arrive on two pages.
func TestMemberPagesDoNotCarryRootGraphsAcrossPages(t *testing.T) {
	old := rootGraphCap
	rootGraphCap = 4
	t.Cleanup(func() { rootGraphCap = old })
	source, sourceStore := newMemberSyncEngine(t, true)
	first := submitUnminedChain(t, source, sourceStore, 3, 1000, provenance.IngressMember)
	second := submitUnminedChainOf(t, source, sourceStore, 3, 2000, provenance.IngressMember, 40_000)
	target, targetStore := newMemberSyncEngine(t, true)
	peer := "http://member.invalid"
	client := &gaspPeerClient{handler: memberHandlerMux(source)}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	logger, _ := backoffTestLogger()
	skipped, err := runBackedOffGASPPull(t.Context(), backoff, logger, peer, memberSyncTestTopic, func() (bool, error) {
		return syncNamedPeerProgress(t.Context(), target, memberSyncTestTopic, peer, 1, oneItemPages{client}, &statusSyncClient{status: http.StatusNoContent}, logger, nil)
	})
	if skipped || err != nil {
		t.Fatalf("member sync: skipped=%v err=%v", skipped, err)
	}
	assertTwoRootGraphs(t, client, first, second)
	if !held(t, targetStore, first) {
		t.Fatal("the first page's root was not admitted")
	}
}

// The standard route's page loop drops it too (syncCanonicalGASPPages).
func TestCanonicalPagesDoNotCarryRootGraphsAcrossPages(t *testing.T) {
	old := rootGraphCap
	rootGraphCap = 4
	t.Cleanup(func() { rootGraphCap = old })
	source, sourceStore := newMemberSyncEngine(t, false)
	first := submitUnminedChain(t, source, sourceStore, 3, 1000, provenance.IngressPublic)
	second := submitUnminedChainOf(t, source, sourceStore, 3, 2000, provenance.IngressPublic, 40_000)
	target, targetStore := newStandardSyncTarget(t)
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	if err := syncStandardPeersOnce(t.Context(), target, oneItemPages{client}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, backoff); err != nil {
		t.Fatalf("standard sync: %v", err)
	}
	assertTwoRootGraphs(t, client, first, second)
	if !held(t, targetStore, first) {
		t.Fatal("the first page's root was not admitted")
	}
}

// assertTwoRootGraphs checks that every node request of both pages named its
// own root as the graph id: four requests each at least (a refused root is listed again) (three transactions and the
// funding one). A map that kept the first page's entries would be full for the
// second page, whose deeper requests would then name an unmined parent.
func assertTwoRootGraphs(t *testing.T, client *gaspPeerClient, first, second transaction.Outpoint) {
	t.Helper()
	graphs, _ := client.take()
	if len(graphs) != 2 || graphs[first.String()] < 4 || graphs[second.String()] < 4 {
		t.Fatalf("node requests by graph id = %v; want at least 4 under each of %s and %s", graphs, first, second)
	}
}

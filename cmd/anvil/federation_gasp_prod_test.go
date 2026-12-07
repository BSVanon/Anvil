package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// newProductionEngine builds the engine the way the daemon does (v3engine.New),
// so eng.Storage is the detached wrapper and not the raw store. Tests that
// build engine.NewEngine around the store directly cannot see a method the
// wrapper fails to pass through.
func newProductionEngine(t *testing.T) *engine.Engine {
	t.Helper()
	root := t.TempDir()
	directory, err := anviloverlay.NewDirectory(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	headerStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	overlaytest.SeedFundingBlock(t, headerStore)
	eng, err := v3engine.New(&v3engine.Config{
		Storage: anvilstorage.New(directory.DB()), HeadersStore: headerStore, LookupDB: directory.DB(), HostingURL: "https://node.invalid",
	})
	if err != nil {
		t.Fatal(err)
	}
	eng.SyncConfiguration = buildSyncConfiguration(eng, []string{"http://peer.invalid"})
	return eng
}

// memberPageClient is a named peer's member route: one page with one output,
// then nothing; a node request for that output is a 410 (permanently
// unavailable), which refuses the item alone. A 404 from the member node route
// means the route is gone and holds the cursor.
type memberPageClient struct {
	outpoint transaction.Outpoint
	score    float64
	mu       sync.Mutex
	pages    int
}

func (c *memberPageClient) Do(request *http.Request) (*http.Response, error) {
	reply := func(status int, body any) (*http.Response, error) {
		raw, _ := json.Marshal(body)
		return &http.Response{StatusCode: status, Header: make(http.Header), Request: request, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	}
	switch request.URL.Path {
	case "/member/requestSyncResponse":
		var wire memberSyncWireRequest
		raw, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(raw, &wire)
		if wire.After != nil {
			return reply(http.StatusOK, memberSyncWireResponse{UTXOList: []*gasp.Output{}, Since: c.score})
		}
		c.mu.Lock()
		c.pages++
		c.mu.Unlock()
		return reply(http.StatusOK, memberSyncWireResponse{
			UTXOList: []*gasp.Output{{Txid: c.outpoint.Txid, OutputIndex: c.outpoint.Index, Score: c.score}},
			Since:    c.score, After: &c.outpoint,
		})
	case "/member/requestForeignGASPNode":
		return reply(http.StatusGone, map[string]string{"error": "gone"})
	default:
		return reply(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// The field defect: the engine the daemon builds holds detachedStorage, which
// had no member sync cursor, so the assertion in syncNamedPeerProgress always
// failed and a named peer pulled nothing. Through the production constructor
// a named pair now reads, advances and persists its cursor.
func TestNamedPeerSyncAdvancesCursorThroughTheProductionEngine(t *testing.T) {
	eng := newProductionEngine(t)
	cursors, ok := eng.Storage.(memberSyncCursorStorage)
	if !ok {
		t.Fatalf("the production engine's storage %T lacks the member sync cursor", eng.Storage)
	}
	if _, ok := eng.Storage.(publicOutputMarker); !ok {
		t.Fatalf("the production engine's storage %T lacks the public-output marker", eng.Storage)
	}
	peer := "http://member.invalid"
	client := &memberPageClient{outpoint: transaction.Outpoint{Txid: chainhash.HashH([]byte("served")), Index: 1}, score: 5}
	backoff := newGASPSyncBackoff(3600, 0)
	if err := syncNamedPeersOnce(t.Context(), eng, []string{peer}, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), nil, backoff); err != nil {
		t.Fatalf("named sync: %v", err)
	}
	for topic := range eng.ListTopicManagers() {
		score, after, err := cursors.GetMemberSyncCursor(t.Context(), peer, topic)
		if err != nil || score != 5 || after == nil || !after.Equal(&client.outpoint) {
			t.Fatalf("%s cursor = %v/%v (err %v), want 5 at %s", topic, score, after, err, client.outpoint.String())
		}
		if !backoff.Allow(peer, topic) {
			t.Fatalf("%s: a pair that advanced is backing off", topic)
		}
	}
}

// slowPeerClient makes one peer eat the whole run deadline and answers every
// other peer at once with an empty page.
type slowPeerClient struct {
	slowHost string
	mu       sync.Mutex
	hosts    []string
}

func (c *slowPeerClient) Do(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.hosts = append(c.hosts, request.URL.Host)
	c.mu.Unlock()
	if request.URL.Host == c.slowHost {
		<-request.Context().Done()
		return nil, request.Context().Err()
	}
	raw, _ := json.Marshal(memberSyncWireResponse{UTXOList: []*gasp.Output{}})
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: request, Body: io.NopCloser(bytes.NewReader(raw))}, nil
}

// A run deadline that a slow peer eats is the run's, not a failure of any
// pair: neither the slow peer nor the healthy one behind it is backed off.
func TestNamedPeerRunDeadlineDoesNotBackOffHealthyPairs(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	slow, healthy := "http://slow.invalid", "http://healthy.invalid"
	client := &slowPeerClient{slowHost: "slow.invalid"}
	backoff := newGASPSyncBackoff(3600, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := syncNamedPeersOnce(ctx, eng, []string{slow, healthy}, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), nil, backoff)
	if err == nil {
		t.Fatal("a run that hit its deadline reported success")
	}
	for topic := range eng.ListTopicManagers() {
		if !backoff.Allow(slow, topic) || !backoff.Allow(healthy, topic) {
			t.Fatalf("%s: a pair was backed off by the run's own deadline (slow allowed %v, healthy allowed %v)", topic, backoff.Allow(slow, topic), backoff.Allow(healthy, topic))
		}
	}
}

// The same rule at the pull wrapper: a failure seen after the run's context
// ended is not recorded, whatever its type; a failure with a live context is.
func TestRunBackedOffPullIgnoresFailuresAfterTheRunEnds(t *testing.T) {
	logger, _ := backoffTestLogger()
	backoff := newGASPSyncBackoff(3600, 0)
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, _ = runBackedOffGASPPull(expired, backoff, logger, "p", "t", func() (bool, error) { return false, context.DeadlineExceeded })
	if !backoff.Allow("p", "t") {
		t.Fatal("a deadline expiry backed the pair off")
	}
	_, _ = runBackedOffGASPPull(t.Context(), backoff, logger, "p", "t", func() (bool, error) { return false, errors.New("peer failed") })
	if backoff.Allow("p", "t") {
		t.Fatal("a failure with a live context did not back the pair off")
	}
}

// A run in which a pair is skipped for backoff is a clean run: it must reach
// RecordSuccess, and must not log at error level.
func TestNamedPeerBackoffSkipIsNotAnErrorRun(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	peers := []string{"http://peer.invalid"}
	backoff := newGASPSyncBackoff(3600, 0)
	for topic := range eng.ListTopicManagers() {
		backoff.Fail(peers[0], topic)
	}
	logger, logs := backoffTestLogger()
	client := &statusSyncClient{status: http.StatusServiceUnavailable}
	if err := syncNamedPeersOnce(t.Context(), eng, peers, client, client, logger, nil, backoff); err != nil {
		t.Fatalf("a run that only skipped backing-off pairs failed: %v", err)
	}
	if client.calls() != 0 || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("requests = %d, log:\n%s", client.calls(), logs.String())
	}
}

// A member page whose items this node refuses still completes: the cursor
// moves, as on the standard path (the member route no longer runs the pinned
// errgroup, where one refused item failed the page).
func TestMemberPageWithRefusedItemsAdvancesTheMemberCursor(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, true)
	first := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressMember)
	last := submitSpendAt(t, source, sourceStore, 2000, 200, provenance.IngressMember)
	handlers := v3engine.NewHandlers(source)
	member := http.NewServeMux()
	member.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
	member.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	target, targetStore := newMemberSyncEngine(t, true)
	target.RegisterTopicManager(memberSyncTestTopic, refusingManager{})
	peer := "http://member.invalid"
	client := &gaspPeerClient{handler: member}
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), nil); err != nil {
		t.Fatalf("member sync: %v", err)
	}
	if held(t, targetStore, first) || held(t, targetStore, last) {
		t.Fatal("a refused item was admitted")
	}
	score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
	if err != nil || score != 200 || after == nil || !after.Equal(&last) {
		t.Fatalf("member cursor = %v/%v (err %v), want 200 at the last served output", score, after, err)
	}
}

// A full backoff table is said once, not silently and not every run.
func TestBackoffTableFullIsLoggedOnce(t *testing.T) {
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	for i := 0; ; i++ {
		if _, _, tracked := backoff.Fail("fill", strings.Repeat("t", 1)+time.Duration(i).String()); !tracked {
			break
		}
	}
	resetBackoffTableFullLog()
	logger, logs := backoffTestLogger()
	for run := 0; run < 3; run++ {
		_, _ = runBackedOffGASPPull(t.Context(), backoff, logger, "new-peer", "t", func() (bool, error) { return false, errors.New("failed") })
	}
	if got := strings.Count(logs.String(), "backoff table is full"); got != 1 {
		t.Fatalf("table-full warnings = %d, want 1:\n%s", got, logs.String())
	}
}

var _ util.HTTPClient = (*memberPageClient)(nil)

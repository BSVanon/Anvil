package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/util"
)

func backoffTestLogger() (*slog.Logger, *syncBuffer) {
	var logs syncBuffer
	return slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), &logs
}

func (c *statusSyncClient) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.paths)
}

// A pull that fails starts the pair's window: the next run sends the peer
// nothing for it, and one warning says why and until when.
func TestStandardGASPFailedPullIsSkippedWithoutARequest(t *testing.T) {
	target, _ := newStandardSyncTarget(t)
	client := &statusSyncClient{status: http.StatusServiceUnavailable}
	backoff := newGASPSyncBackoff(3600, 0)
	logger, logs := backoffTestLogger()
	for run := 0; run < 3; run++ {
		// The standard run keeps the pinned engine's contract: one peer's
		// failure does not fail the run.
		if err := syncStandardPeersOnce(t.Context(), target, client, logger, nil, backoff); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if got := client.calls(); got != 1 {
			t.Fatalf("after run %d the peer saw %d requests, want 1", run, got)
		}
	}
	out := logs.String()
	if strings.Count(out, "made no progress; backing off") != 1 || !strings.Contains(out, "window=1h0m0s") ||
		!strings.Contains(out, "peer=source.invalid ") || strings.Contains(out, standardSyncPeer) {
		t.Fatalf("want one backoff warning with the peer host and a one-interval window:\n%s", out)
	}
	if strings.Count(out, "skipped; peer is backing off") != 2 {
		t.Fatalf("want a skip line for each skipped run:\n%s", out)
	}
}

// fullPageClient serves the same full page at one score on every request.
type fullPageClient struct {
	body  []byte
	pages atomic.Int64
}

func (c *fullPageClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path != "/requestSyncResponse" {
		return fixedSyncResponse(request, http.StatusNotFound, "")
	}
	c.pages.Add(1)
	return fixedSyncResponse(request, http.StatusOK, string(c.body))
}

// A full page that cannot move the cursor (every item at one score) is a
// stall, not a catch-up: the pair backs off instead of pulling the same page
// every cycle.
func TestStandardGASPFullStalledPageBacksOff(t *testing.T) {
	target, targetStore := newStandardSyncTarget(t)
	targetStore.SetClock(func() time.Time { return time.Unix(10, 0) })
	outputs := make([]*gasp.Output, 0, engine.DefaultGASPSyncLimit)
	for i := 0; i < engine.DefaultGASPSyncLimit; i++ {
		hash := chainhash.DoubleHashH([]byte(fmt.Sprintf("held-%04d", i)))
		if err := targetStore.InsertOutputs(t.Context(), memberSyncTestTopic, &hash, []uint32{0}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, &gasp.Output{Txid: hash, Score: 10})
	}
	body, err := json.Marshal(&gasp.InitialResponse{UTXOList: outputs})
	if err != nil {
		t.Fatal(err)
	}
	client := &fullPageClient{body: body}
	backoff := newGASPSyncBackoff(3600, 0)
	tracker := gaspstatus.New(3600)
	logger, logs := backoffTestLogger()
	// The first run moves the cursor from 0 to 10, which is progress, then
	// stalls on its second page.
	if err := syncStandardPeersOnce(t.Context(), target, client, logger, tracker, backoff); err != nil {
		t.Fatal(err)
	}
	if !backoff.Allow(standardSyncPeer, memberSyncTestTopic) || client.pages.Load() != 2 {
		t.Fatalf("first run: pages %d, allowed %v; want 2 pages and no backoff after progress", client.pages.Load(), backoff.Allow(standardSyncPeer, memberSyncTestTopic))
	}
	// The second run starts at 10 and only stalls.
	if err := syncStandardPeersOnce(t.Context(), target, client, logger, tracker, backoff); err != nil {
		t.Fatal(err)
	}
	if backoff.Allow(standardSyncPeer, memberSyncTestTopic) || client.pages.Load() != 3 {
		t.Fatalf("stalled run: pages %d, want 3 and the pair backing off", client.pages.Load())
	}
	if err := syncStandardPeersOnce(t.Context(), target, client, logger, tracker, backoff); err != nil {
		t.Fatal(err)
	}
	if client.pages.Load() != 3 {
		t.Fatalf("a backing-off pair was pulled: pages %d", client.pages.Load())
	}
	out := logs.String()
	if strings.Count(out, `msg="canonical GASP sync stalled on a full equal-score page"`) != 1 || strings.Count(out, "made no progress; backing off") != 1 {
		t.Fatalf("want one stall warning and one backoff warning:\n%s", out)
	}
}

// A pair that recovers is cleared at once: the window does not outlive the
// failure.
func TestStandardGASPProgressClearsBackoff(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newStandardSyncTarget(t)
	// A window this short has already ended when the next run starts.
	backoff := peerhygiene.NewSyncBackoff(time.Nanosecond, time.Nanosecond)
	logger, logs := backoffTestLogger()
	if err := syncStandardPeersOnce(t.Context(), target, &statusSyncClient{status: http.StatusBadGateway}, logger, nil, backoff); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "made no progress; backing off") {
		t.Fatalf("the failure did not start a window:\n%s", logs.String())
	}
	time.Sleep(time.Millisecond)
	if err := syncStandardPeersOnce(t.Context(), target, &gaspPeerClient{handler: canonicalGASPMux(source)}, logger, nil, backoff); err != nil {
		t.Fatal(err)
	}
	if !held(t, targetStore, spend) {
		t.Fatal("the recovered pull did not admit the served output")
	}
	if !strings.Contains(logs.String(), "recovered; backoff cleared") {
		t.Fatalf("progress did not clear the pair:\n%s", logs.String())
	}
	// Cleared, not merely expired: a new failure starts again at the base.
	if window, _, _ := backoff.Fail(standardSyncPeer, memberSyncTestTopic); window != time.Nanosecond {
		t.Fatalf("window after recovery = %v, want the base", window)
	}
}

// The named-peer loop skips a backing-off pair the same way. A skip is the
// backoff working, so the run that skipped is not reported as failed (it would
// log at error level every run for the length of the window).
func TestNamedPeerFailedPullIsSkippedAndSkipIsNotAnError(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	peers := []string{"http://peer.invalid"}
	auth := &statusSyncClient{status: http.StatusServiceUnavailable}
	probe := &statusSyncClient{status: http.StatusServiceUnavailable}
	backoff := newGASPSyncBackoff(3600, 0)
	logger, _ := backoffTestLogger()
	topics := len(eng.ListTopicManagers())
	if err := syncNamedPeersOnce(t.Context(), eng, peers, auth, probe, logger, nil, backoff); err == nil {
		t.Fatal("a run whose pulls all failed reported success")
	}
	if auth.calls() != topics || probe.calls() != topics {
		t.Fatalf("first run: member requests %d, probes %d, want %d each", auth.calls(), probe.calls(), topics)
	}
	if err := syncNamedPeersOnce(t.Context(), eng, peers, auth, probe, logger, nil, backoff); err != nil {
		t.Fatalf("second run, every pair backing off = %v, want nil", err)
	}
	if auth.calls() != topics || probe.calls() != topics {
		t.Fatalf("second run sent requests for backing-off pairs: member %d, probes %d", auth.calls(), probe.calls())
	}
}

// A run in which every pair that was due is backing off pulled nothing, so it
// must not stamp a fresh sync: /overlay/query readiness would say the node is
// current while every named pair is stalled. The count of such pairs is kept
// for the operator, and it names no peer.
func TestAllPairsBackingOffIsNotAFreshSync(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	peer := "http://peer.invalid"
	failing := &statusSyncClient{status: http.StatusServiceUnavailable}
	healthy := &countingEmptyClient{}
	backoff := newGASPSyncBackoff(3600, 0)
	tracker := gaspstatus.New(3600)
	logger, _ := backoffTestLogger()
	topics := len(eng.ListTopicManagers())

	runOnce := func(client util.HTTPClient) error {
		var stats gaspRunStats
		err := syncNamedPeersRun(t.Context(), eng, []string{peer}, client, &statusSyncClient{status: http.StatusServiceUnavailable}, logger, tracker, backoff, &stats)
		recordGASPRun(logger, tracker, &stats, err, false)
		return err
	}
	_ = runOnce(failing) // every pair fails and starts a window
	if got := tracker.Snapshot().LastSyncUnix; got != 0 {
		t.Fatalf("a run whose pulls all failed stamped a sync at %d", got)
	}
	if err := runOnce(failing); err != nil {
		t.Fatalf("second run = %v, want nil", err)
	}
	if got := tracker.Snapshot().LastSyncUnix; got != 0 {
		t.Fatalf("a run in which every pair was backing off stamped a sync at %d", got)
	}
	if got := tracker.BackingOffPairs(); got != topics {
		t.Fatalf("backing-off pairs = %d, want %d", got, topics)
	}
	if warning := tracker.BackoffWarning(); warning == "" || strings.Contains(warning, peer) || strings.Contains(warning, memberSyncTestTopic) {
		t.Fatalf("backoff warning = %q; want a count that names no peer or topic", warning)
	}

	// A run with a pair that pulled is a sync, even beside a backing-off pair.
	other := newGASPSyncBackoff(3600, 0)
	if err := func() error {
		var stats gaspRunStats
		err := syncNamedPeersRun(t.Context(), eng, []string{peer}, healthy, &countingSyncClient{}, logger, tracker, other, &stats)
		recordGASPRun(logger, tracker, &stats, err, false)
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	if tracker.Snapshot().LastSyncUnix == 0 {
		t.Fatal("a run that pulled every pair did not stamp a sync")
	}
	if tracker.BackingOffPairs() != 0 {
		t.Fatalf("backing-off pairs after a clean run = %d, want 0", tracker.BackingOffPairs())
	}
}

// A named peer with nothing new answers a short empty page: healthy, so it is
// pulled again next run.
func TestNamedPeerEmptyPageDoesNotBackOff(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, true)
	client := &countingEmptyClient{}
	backoff := newGASPSyncBackoff(3600, 0)
	topics := int64(len(eng.ListTopicManagers()))
	for run := int64(1); run <= 2; run++ {
		if err := syncNamedPeersOnce(t.Context(), eng, []string{"http://peer.invalid"}, client, &countingSyncClient{}, slog.Default(), nil, backoff); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if got := client.calls.Load(); got != run*topics {
			t.Fatalf("after run %d: member requests %d, want %d", run, got, run*topics)
		}
	}
}

// The count of pairs backing off reaches the operator's health report and
// nothing of it reaches the public status.
func TestSyncBackoffCountIsAnOperatorOnlyHealthCheck(t *testing.T) {
	headerStore, err := headers.NewTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	srv := api.NewServer(api.ServerConfig{NodeName: "test", HeaderStore: headerStore, AuthToken: "token"})
	t.Cleanup(srv.Close)
	tracker := gaspstatus.New(60)
	registerSyncBackoffHealthCheck(srv, tracker)
	tracker.SetBackingOffPairs(2)
	public := httptest.NewRecorder()
	srv.Handler().ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/status", nil))
	if strings.Contains(public.Body.String(), "backing off") || strings.Contains(public.Body.String(), "overlay_sync_backoff") {
		t.Fatalf("public status shows the backoff check: %s", public.Body.String())
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/doctor", nil)
	request.Header.Set("Authorization", "Bearer token")
	admin := httptest.NewRecorder()
	srv.Handler().ServeHTTP(admin, request)
	if !strings.Contains(admin.Body.String(), "overlay_sync_backoff") || !strings.Contains(admin.Body.String(), "2 peer/topic pair(s) are backing off") {
		t.Fatalf("operator doctor lacks the backoff check: %s", admin.Body.String())
	}
}

// A standard run in which every due pull failed, with no pair in backoff yet,
// pulled nothing: it must not stamp a fresh sync, which wallets read as
// readiness. A run with no due pairs at all (nothing configured) has nothing to
// be behind on and still counts as synced.
func TestStandardRunWhereEveryPullFailedIsNotAFreshSync(t *testing.T) {
	target, _ := newStandardSyncTarget(t)
	tracker := gaspstatus.New(1800)
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	logger := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	var stats gaspRunStats
	err := syncStandardPeersRun(t.Context(), target, &statusSyncClient{status: http.StatusServiceUnavailable}, logger, tracker, backoff, &stats)
	recordGASPRun(logger, tracker, &stats, err, true)
	if stats.failed != 1 || stats.completed != 0 || !stats.stalled() {
		t.Fatalf("stats = %+v, want one failed pull and a stalled run", stats)
	}
	if snap := tracker.Snapshot(); snap.LastSyncUnix != 0 || snap.InitialSyncDone {
		t.Fatalf("a run where every pull failed stamped a fresh sync: %+v", snap)
	}

	empty, _ := newStandardSyncTarget(t)
	empty.SyncConfiguration = nil
	fresh := gaspstatus.New(1800)
	var none gaspRunStats
	err = syncStandardPeersRun(t.Context(), empty, &statusSyncClient{status: http.StatusServiceUnavailable}, logger, fresh, backoff, &none)
	recordGASPRun(logger, fresh, &none, err, true)
	if none.stalled() || fresh.Snapshot().LastSyncUnix == 0 {
		t.Fatalf("a run with no due pairs did not count as synced: %+v", none)
	}
}

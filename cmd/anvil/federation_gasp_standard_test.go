package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const standardSyncPeer = "http://source.invalid"

func TestGASPPageLoggingUsesConfiguredTopicAndFilteredPeer(t *testing.T) {
	prev := logaddr.Current()
	logaddr.SetMode(logaddr.Full)
	t.Cleanup(func() { logaddr.SetMode(prev) })
	for _, tc := range []struct {
		endpoint string
		fields   string
	}{
		{"https://user:password@192.0.2.45:8443/private?query#fragment", "topic=tm_test peer=192.0.2.45:8443"},
		{"wss://user:password@192.0.2.45:8443/private?query#fragment", "topic=tm_test peer=192.0.2.45:8443"},
		{"https://192.0.2.45:invalid/private?query#fragment", "topic=tm_test"},
	} {
		var output strings.Builder
		logger, prefix := gaspPageLogging(slog.New(slog.NewTextHandler(&output, nil)), "tm_test", tc.endpoint)
		logger.Info("GASP sync completed")
		if prefix != "[GASP Sync of tm_test]" || !strings.HasSuffix(output.String(), tc.fields+"\n") {
			t.Errorf("SDK prefix %q, record %q", prefix, output.String())
		}
	}
}

// gaspPeerClient serves GASP requests from a handler and records, for each
// node request, the graph it belongs to.
type gaspPeerClient struct {
	handler http.Handler

	mu        sync.Mutex
	syncCalls int
	graphs    map[string]int
}

func (c *gaspPeerClient) Do(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	switch request.URL.Path {
	case "/requestSyncResponse", "/member/requestSyncResponse":
		c.syncCalls++
	case "/requestForeignGASPNode", "/member/requestForeignGASPNode":
		body, err := io.ReadAll(request.Body)
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		var wire struct {
			GraphID *transaction.Outpoint `json:"graphID"`
		}
		if json.Unmarshal(body, &wire) == nil && wire.GraphID != nil {
			if c.graphs == nil {
				c.graphs = make(map[string]int)
			}
			c.graphs[wire.GraphID.String()]++
		}
	}
	c.mu.Unlock()
	return syncHandlerClient{handler: c.handler}.Do(request)
}

// takeGraphs returns the graphs requested since the last call, and the number
// of page requests.
func (c *gaspPeerClient) take() (graphs map[string]int, syncCalls int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	graphs, syncCalls = c.graphs, c.syncCalls
	c.graphs, c.syncCalls = nil, 0
	return graphs, syncCalls
}

func canonicalGASPMux(source *engine.Engine) *http.ServeMux {
	handlers := v3engine.NewHandlers(source)
	mux := http.NewServeMux()
	mux.HandleFunc("/requestSyncResponse", handlers.RequestSyncResponse)
	mux.HandleFunc("/requestForeignGASPNode", handlers.RequestForeignGASPNode)
	return mux
}

// submitSpendAt admits an unmined spend of the funding output on eng at score
// time at. Its only input is the funding output, which no node in these tests
// holds, so a node that receives it must ask the remote for that input.
func submitSpendAt(t *testing.T, eng *engine.Engine, store *anvilstorage.Storage, satoshis uint64, at int64, ingress provenance.Ingress) transaction.Outpoint {
	t.Helper()
	store.SetClock(func() time.Time { return time.Unix(at, 0) })
	atomic, tx := taggedSpendingTx(t, satoshis)
	submitMemberFixTx(t, eng, tx, atomic, ingress)
	return transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
}

func topScore(t *testing.T, store *anvilstorage.Storage) float64 {
	t.Helper()
	outputs, err := store.FindUTXOsForTopic(context.Background(), memberSyncTestTopic, 0, 0, false)
	if err != nil || len(outputs) == 0 {
		t.Fatalf("source outputs = %d, err = %v", len(outputs), err)
	}
	var top float64
	for _, output := range outputs {
		top = max(top, output.Score)
	}
	return top
}

// newStandardSyncTarget is a public node that pulls the test topic from one
// configured peer on the standard path.
func newStandardSyncTarget(t *testing.T) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	target, store := newMemberSyncEngine(t, false)
	target.SyncConfiguration = map[string]engine.SyncConfiguration{
		memberSyncTestTopic: {Type: engine.SyncConfigurationPeers, Peers: []string{standardSyncPeer}, Concurrency: 1},
	}
	return target, store
}

func held(t *testing.T, store *anvilstorage.Storage, outpoint transaction.Outpoint) bool {
	t.Helper()
	topic := memberSyncTestTopic
	output, err := store.FindOutput(context.Background(), &outpoint, &topic, nil, false)
	return err == nil && output != nil
}

// The field failure: a remote serves an output whose input this node lacks.
// The node now asks the remote for that input, admits the output, and moves
// its cursor; before, the node failed with not-found and the page with it.
func TestStandardGASPSyncRequestsAnInputItDoesNotHold(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newStandardSyncTarget(t)
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	if err := syncStandardPeersOnce(t.Context(), target, client, slog.Default(), nil, backoff); err != nil {
		t.Fatalf("standard sync: %v", err)
	}
	if !held(t, targetStore, spend) {
		t.Fatal("the served output was not admitted")
	}
	if graphs, _ := client.take(); graphs[spend.String()] < 2 {
		t.Fatalf("node requests by graph = %v, want the output and its missing input", graphs)
	}
	cursor, err := targetStore.GetLastInteraction(t.Context(), standardSyncPeer, memberSyncTestTopic)
	if want := topScore(t, sourceStore); err != nil || cursor != want {
		t.Fatalf("cursor = %v (err %v), want %v", cursor, err, want)
	}
	// Caught up: a short page with nothing new is healthy, so every later run
	// still pulls, and asks for no node.
	for run := 0; run < 2; run++ {
		if err := syncStandardPeersOnce(t.Context(), target, client, slog.Default(), nil, backoff); err != nil {
			t.Fatalf("caught-up run %d: %v", run, err)
		}
		if graphs, syncCalls := client.take(); syncCalls != 1 || len(graphs) != 0 {
			t.Fatalf("caught-up run %d: page requests %d, node requests %v; want 1 and none", run, syncCalls, graphs)
		}
	}
}

func TestGASPSkipsFullTopicAndResumesWhenStorageHasRoom(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	remoteOutput := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	target, targetStore := newStandardSyncTarget(t)
	const otherTopic = "tm_member_second"
	target.SyncConfiguration[otherTopic] = engine.SyncConfiguration{Type: engine.SyncConfigurationPeers, Peers: []string{standardSyncPeer}, Concurrency: 1}
	if _, err := targetStore.RebuildTopicSize(t.Context(), memberSyncTestTopic); err != nil {
		t.Fatal(err)
	}
	if _, err := targetStore.RebuildTopicSize(t.Context(), otherTopic); err != nil {
		t.Fatal(err)
	}
	otherBeef, otherTx := sizedMemberSyncBEEF(t, 1500)
	sourceStore.SetClock(func() time.Time { return time.Unix(150, 0) })
	if err := sourceStore.InsertOutputs(t.Context(), otherTopic, otherTx.TxID(), []uint32{0}, nil, otherBeef, nil); err != nil {
		t.Fatal(err)
	}
	otherRemote := transaction.Outpoint{Txid: *otherTx.TxID(), Index: 0}
	_, localTx := taggedSpendingTx(t, 1)
	for range 20 {
		localTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: localTx.Outputs[0].LockingScript})
	}
	localBeef, err := transaction.NewBeefFromTransaction(localTx)
	if err != nil {
		t.Fatal(err)
	}
	if err := targetStore.InsertOutputs(t.Context(), memberSyncTestTopic, localTx.TxID(), []uint32{0}, nil, localBeef, nil); err != nil {
		t.Fatal(err)
	}
	full := mustStoredTopicSize(t, targetStore, memberSyncTestTopic)
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	ctx := withGASPTopicQuotaGate(t.Context(), newGASPTopicQuotaGate(targetStore, int64(full.Charged())))
	tracker := gaspstatus.New(300)
	tracker.MarkEnabled()

	for run := 0; run < 2; run++ {
		stats := new(gaspRunStats)
		err := syncStandardPeersRun(ctx, target, client, logger, tracker, backoff, stats)
		recordGASPRun(logger, tracker, stats, err, run == 0)
		if err != nil {
			t.Fatalf("full run %d: %v", run, err)
		}
		graphs, syncCalls := client.take()
		if graphs[remoteOutput.String()] != 0 || (run == 0 && syncCalls == 0) {
			t.Fatalf("full run %d downloaded pages=%d graphs=%v", run, syncCalls, graphs)
		}
		if run == 0 && graphs[otherRemote.String()] == 0 {
			t.Fatalf("other topic graph was not pulled: %v", graphs)
		}
	}
	if snap := tracker.Snapshot(); !snap.Enabled || snap.InitialSyncDone || snap.LastSyncUnix != 0 || snap.IntervalSecs != 300 {
		t.Fatalf("X-Overlay-Gasp-* readiness inputs changed after quota skips: %+v", snap)
	}
	other := otherTopic
	if output, err := targetStore.FindOutput(t.Context(), &otherRemote, &other, nil, false); err != nil || output == nil {
		t.Fatalf("other topic output was not admitted: %+v, %v", output, err)
	}
	if got := strings.Count(logs.String(), "GASP sync skipping topic at stored-bytes quota"); got != 1 {
		t.Fatalf("skip transition logs=%d, logs:\n%s", got, logs.String())
	}
	if got := strings.Count(logs.String(), `msg="GASP sync topic" topic=tm_member_second peers=1`); got != 2 {
		t.Fatalf("other topic runs=%d, want 2; logs:\n%s", got, logs.String())
	}
	localOutpoint := &transaction.Outpoint{Txid: *localTx.TxID(), Index: 0}
	if err := targetStore.DeleteOutput(t.Context(), localOutpoint, memberSyncTestTopic); err != nil {
		t.Fatal(err)
	}
	stats := new(gaspRunStats)
	err = syncStandardPeersRun(ctx, target, client, logger, tracker, backoff, stats)
	recordGASPRun(logger, tracker, stats, err, false)
	if err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	graphs, syncCalls := client.take()
	if syncCalls == 0 || graphs[remoteOutput.String()] == 0 {
		t.Fatalf("resumed run pages=%d graphs=%v", syncCalls, graphs)
	}
	if got := strings.Count(logs.String(), "GASP sync resuming topic below stored-bytes quota"); got != 1 {
		t.Fatalf("resume transition logs=%d, logs:\n%s", got, logs.String())
	}
	if snap := tracker.Snapshot(); !snap.InitialSyncDone || snap.LastSyncUnix == 0 {
		t.Fatalf("readiness did not advance after every topic ran: %+v", snap)
	}
	live := mustStoredTopicSize(t, targetStore, memberSyncTestTopic)
	rebuilt, err := targetStore.RebuildTopicSize(t.Context(), memberSyncTestTopic)
	if err != nil || rebuilt != live {
		t.Fatalf("live size %+v, rebuilt %+v, err %v", live, rebuilt, err)
	}
}

func sizedMemberSyncBEEF(t *testing.T, satoshis uint64) (*transaction.Beef, *transaction.Transaction) {
	t.Helper()
	_, tx := taggedSpendingTx(t, satoshis)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef, tx
}

func TestGASPQuotaGateDoesNotTrustCounterAfterFailedRebuild(t *testing.T) {
	_, store := newMemberSyncEngine(t, false)
	if _, err := store.RebuildTopicSize(t.Context(), memberSyncTestTopic); err != nil {
		t.Fatal(err)
	}
	beef, tx := sizedMemberSyncBEEF(t, 1)
	if err := store.InsertOutputs(t.Context(), memberSyncTestTopic, tx.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	size := mustStoredTopicSize(t, store, memberSyncTestTopic)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.RebuildTopicSize(canceled, memberSyncTestTopic); !errors.Is(err, context.Canceled) {
		t.Fatalf("failed rebuild error=%v", err)
	}
	if store.TopicSizeRebuilt(memberSyncTestTopic) {
		t.Fatal("failed rebuild left the stale counter trusted")
	}
	gate := newGASPTopicQuotaGate(store, int64(size.Bytes))
	if skip, err := gate.skip(memberSyncTestTopic, slog.Default()); err != nil || skip {
		t.Fatalf("gate skip=%t err=%v, want stale counter ignored", skip, err)
	}
}

func mustStoredTopicSize(t *testing.T, store *anvilstorage.Storage, topic string) anvilstorage.TopicSize {
	t.Helper()
	size, counted, err := store.TopicStoredSize(topic)
	if err != nil || !counted {
		t.Fatalf("topic size counted=%t size=%+v err=%v", counted, size, err)
	}
	return size
}

// quotaFullManager refuses every admission the way a declared topic at its
// stored-bytes quota does. That is this node's state, not the item's, so a page
// that meets it holds its cursor (TestStandardGASPPageHoldsCursorWhenStoreFull).
type quotaFullManager struct{ memberSyncTestManager }

func (quotaFullManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{}, fmt.Errorf("admission refused: %w", v3engine.ErrDeclaredStorageFull)
}

// refusingManager admits nothing, as a topic manager does for an output that
// is not topical: a refusal of the item alone.
type refusingManager struct{ memberSyncTestManager }

func (refusingManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	return overlay.AdmittanceInstructions{}, nil
}

// A node that refuses what a peer serves no longer re-downloads the peer's
// whole topic every cycle: the page completes past the refused items, the
// cursor moves, and the next run asks only for the item at the cursor's score
// (the cursor is inclusive, as canonical GASP's is).
func TestStandardGASPPageCompletesPastRefusedItems(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, false)
	first := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressPublic)
	last := submitSpendAt(t, source, sourceStore, 2000, 200, provenance.IngressPublic)
	target, targetStore := newStandardSyncTarget(t)
	target.RegisterTopicManager(memberSyncTestTopic, refusingManager{})
	client := &gaspPeerClient{handler: canonicalGASPMux(source)}
	backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	if err := syncStandardPeersOnce(t.Context(), target, client, logger, nil, backoff); err != nil {
		t.Fatalf("first run: %v", err)
	}
	graphs, _ := client.take()
	if graphs[first.String()] == 0 || graphs[last.String()] == 0 {
		t.Fatalf("first run node requests by graph = %v, want both served items tried", graphs)
	}
	if held(t, targetStore, first) || held(t, targetStore, last) {
		t.Fatal("a refused item was admitted")
	}
	// The pinned engine reports the refused dependency itself and returns a
	// generic "not all inputs could be resolved" for the item.
	if !strings.Contains(logs.String(), `msg="GASP page items not admitted" topic=`+memberSyncTestTopic+" failed=2 page=2 ") {
		t.Fatalf("the refusals were not counted on the page:\n%s", logs.String())
	}
	// The warning counts and classifies this page's skipped items, and the run
	// says, once per topic, how many peers it will pull.
	for _, want := range []string{"skipped_1=", "skipped_2=",
		"msg=\"GASP sync topic\" topic=" + memberSyncTestTopic + " peers=1"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), first.Txid.String()) || strings.Contains(logs.String(), last.Txid.String()) {
		t.Fatalf("a skipped output's ID reached the log:\n%s", logs.String())
	}
	cursor, err := targetStore.GetLastInteraction(t.Context(), standardSyncPeer, memberSyncTestTopic)
	if want := topScore(t, sourceStore); err != nil || cursor != want {
		t.Fatalf("cursor = %v (err %v), want %v past both refused items", cursor, err, want)
	}

	for run := 0; run < 2; run++ {
		if err := syncStandardPeersOnce(t.Context(), target, client, logger, nil, backoff); err != nil {
			t.Fatalf("later run %d: %v", run, err)
		}
		graphs, syncCalls := client.take()
		if syncCalls != 1 || graphs[first.String()] != 0 || graphs[last.String()] == 0 || len(graphs) != 1 {
			t.Fatalf("later run %d: page requests %d, node requests by graph %v; want one page and only the item at the cursor", run, syncCalls, graphs)
		}
	}
}

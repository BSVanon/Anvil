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

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const standardSyncPeer = "http://source.invalid"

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
	if !strings.Contains(logs.String(), "GASP page items not admitted\" failed=2 page=2") {
		t.Fatalf("the refusals were not counted on the page:\n%s", logs.String())
	}
	// The warning names this page's skipped items by outpoint, and the run
	// says, once per topic, how many peers it will pull.
	for _, want := range []string{"skipped_1=", "skipped_2=", first.String() + " ", last.String() + " ",
		"msg=\"GASP sync topic\" topic=" + memberSyncTestTopic + " peers=1"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, logs.String())
		}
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

// The named-peer path has the same storage: its canonical fallback and its
// member route both ask the peer for an input this node lacks.
func TestNamedPeerGASPRequestsAnInputItDoesNotHold(t *testing.T) {
	source, sourceStore := newMemberSyncEngine(t, true)
	spend := submitSpendAt(t, source, sourceStore, 1000, 100, provenance.IngressMember)
	handlers := v3engine.NewHandlers(source)
	peer := "http://member.invalid"

	t.Run("canonical fallback", func(t *testing.T) {
		legacy := http.NewServeMux()
		legacy.HandleFunc("/requestSyncResponse", handlers.MemberRequestSyncResponse)
		legacy.HandleFunc("/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
		target, targetStore := newMemberSyncEngine(t, true)
		auth404 := &statusSyncClient{status: http.StatusNotFound}
		if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, auth404, syncHandlerClient{handler: legacy}, slog.Default(), nil); err != nil {
			t.Fatalf("fallback sync: %v", err)
		}
		if !held(t, targetStore, spend) {
			t.Fatal("the served output was not admitted")
		}
		cursor, err := targetStore.GetLastInteraction(t.Context(), peer+"#anvil-public-fallback", memberSyncTestTopic)
		if err != nil || cursor <= 0 {
			t.Fatalf("fallback cursor = %v (err %v), want it past the served output", cursor, err)
		}
	})

	t.Run("member route", func(t *testing.T) {
		member := http.NewServeMux()
		member.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
		member.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
		target, targetStore := newMemberSyncEngine(t, true)
		client := &gaspPeerClient{handler: member}
		if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, slog.Default(), nil); err != nil {
			t.Fatalf("member sync: %v", err)
		}
		if !held(t, targetStore, spend) {
			t.Fatal("the served output was not admitted")
		}
		if graphs, _ := client.take(); graphs[spend.String()] < 2 {
			t.Fatalf("node requests by graph = %v, want the output and its missing input", graphs)
		}
		score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
		if err != nil || score <= 0 || after == nil {
			t.Fatalf("member cursor = %v/%v (err %v), want it past the served output", score, after, err)
		}
	})
}

// discoverSHIPSyncPeers is the pinned engine's discovery, ported unchanged:
// SHIP records for the topic's protocol, deduplicated, without this node.
func TestSHIPDiscoveryPortFindsAdvertisedPeers(t *testing.T) {
	wallet := newFederationTestWallet(t)
	eng, store := newMemberSyncEngine(t, false)
	eng.Advertiser = federation.NewAdvertiser(wallet, eng.HostingURL, nil, nil, store)
	token := admintoken.NewOverlayAdminToken(wallet)
	advert := func(protocol overlay.Protocol, domain, name string) *lookup.OutputListItem {
		lock, err := token.Lock(context.Background(), protocol, domain, name)
		if err != nil {
			t.Fatal(err)
		}
		tx := transaction.NewTransaction()
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		body, err := beef.AtomicBytes(tx.TxID())
		if err != nil {
			t.Fatal(err)
		}
		return &lookup.OutputListItem{Beef: body, OutputIndex: 0}
	}
	eng.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList,
		Outputs: []*lookup.OutputListItem{
			advert(overlay.ProtocolSHIP, "https://peer-a.invalid", "tm_ship"),
			advert(overlay.ProtocolSHIP, "https://peer-a.invalid", "tm_ship"),
			advert(overlay.ProtocolSHIP, eng.HostingURL, "tm_ship"),
			advert(overlay.ProtocolSLAP, "https://peer-b.invalid", "ls_ship"),
			{Beef: []byte("not a BEEF"), OutputIndex: 0},
		},
	}}
	peers, err := discoverSHIPSyncPeers(t.Context(), eng, "tm_ship")
	if err != nil || len(peers) != 1 || peers[0] != "https://peer-a.invalid" {
		t.Fatalf("tm_ship peers = %v (err %v), want only https://peer-a.invalid", peers, err)
	}
	if peers, err := discoverSHIPSyncPeers(t.Context(), eng, "tm_slap"); err != nil || len(peers) != 1 || peers[0] != "https://peer-b.invalid" {
		t.Fatalf("tm_slap peers = %v (err %v), want only https://peer-b.invalid", peers, err)
	}
	if peers, err := discoverSHIPSyncPeers(t.Context(), eng, memberSyncTestTopic); err != nil || len(peers) != 0 {
		t.Fatalf("peers for a topic with no discovery protocol = %v (err %v), want none", peers, err)
	}
}

// countingErrResolver answers every ls_ship query with err, counting them.
type countingErrResolver struct {
	publicationLookupResolver
	mu      sync.Mutex
	queries int
	err     error
}

func (r *countingErrResolver) Query(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries++
	return nil, r.err
}

// A SHIP-type topic the pinned engine has no discovery protocol for makes no
// ls_ship query at all.
func TestSHIPDiscoveryMakesNoQueryForATopicWithoutAProtocol(t *testing.T) {
	eng, _ := newMemberSyncEngine(t, false)
	resolver := &countingErrResolver{err: errors.New("must not be asked")}
	eng.LookupResolver = resolver
	if peers, err := discoverSHIPSyncPeers(t.Context(), eng, memberSyncTestTopic); err != nil || len(peers) != 0 {
		t.Fatalf("peers = %v, err = %v", peers, err)
	}
	if resolver.queries != 0 {
		t.Fatalf("ls_ship queries = %d, want none", resolver.queries)
	}
	if _, err := discoverSHIPSyncPeers(t.Context(), eng, "tm_ship"); err == nil || resolver.queries != 1 {
		t.Fatalf("tm_ship: err = %v queries = %d, want the lookup error after one query", err, resolver.queries)
	}
}

// One SHIP topic whose discovery fails does not leave the other topics
// unsynced; the run still reports the failure.
func TestStandardGASPDiscoveryErrorContinuesToTheNextTopic(t *testing.T) {
	target, _ := newStandardSyncTarget(t)
	target.SyncConfiguration["tm_ship"] = engine.SyncConfiguration{Type: engine.SyncConfigurationSHIP, Concurrency: 1}
	failure := errors.New("tracker unreachable")
	target.LookupResolver = &countingErrResolver{err: failure}
	client := &statusSyncClient{status: http.StatusNoContent}
	// The map order is random: run a few times so both orders occur.
	for run := 0; run < 8; run++ {
		backoff := peerhygiene.NewSyncBackoff(time.Hour, 24*time.Hour)
		client.mu.Lock()
		client.paths = nil
		client.mu.Unlock()
		err := syncStandardPeersOnce(t.Context(), target, client, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, backoff)
		if !errors.Is(err, failure) {
			t.Fatalf("run %d: err = %v, want the discovery failure", run, err)
		}
		client.mu.Lock()
		reached := len(client.paths)
		client.mu.Unlock()
		if reached == 0 {
			t.Fatalf("run %d: the configured peer was not pulled after a discovery failure", run)
		}
	}
}

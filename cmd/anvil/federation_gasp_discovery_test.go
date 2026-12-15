package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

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

func TestStandardGASPDiscoveryErrorContinuesToTheNextTopic(t *testing.T) {
	target, _ := newStandardSyncTarget(t)
	target.SyncConfiguration["tm_ship"] = engine.SyncConfiguration{Type: engine.SyncConfigurationSHIP, Concurrency: 1}
	failure := errors.New("tracker unreachable")
	target.LookupResolver = &countingErrResolver{err: failure}
	client := &statusSyncClient{status: http.StatusNoContent}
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

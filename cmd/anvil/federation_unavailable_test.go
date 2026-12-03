package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type unavailablePageClient struct {
	mu        sync.Mutex
	outputs   []*gasp.Output
	damaged   transaction.Outpoint
	valid     *gasp.Node
	nodeCalls map[chainhash.Hash]int
}

func newUnavailablePageClient() (*unavailablePageClient, transaction.Outpoint) {
	damagedHash := chainhash.DoubleHashH([]byte("permanently unavailable output"))
	damaged := transaction.Outpoint{Txid: damagedHash}
	validTx := overlaytest.FundingTx()
	validOutpoint := transaction.Outpoint{Txid: *validTx.TxID()}
	proof := validTx.MerklePath.Hex()
	return &unavailablePageClient{
		outputs: []*gasp.Output{
			{Txid: damaged.Txid, Score: 10},
			{Txid: validOutpoint.Txid, Score: 20},
		},
		damaged: damaged,
		valid: &gasp.Node{
			GraphID: &validOutpoint, RawTx: validTx.Hex(), OutputIndex: 0, Proof: &proof,
		},
		nodeCalls: make(map[chainhash.Hash]int),
	}, validOutpoint
}

func (c *unavailablePageClient) Do(request *http.Request) (*http.Response, error) {
	if strings.HasSuffix(request.URL.Path, "/requestSyncResponse") {
		var initial memberSyncWireRequest
		_ = json.NewDecoder(request.Body).Decode(&initial)
		page := make([]*gasp.Output, 0, len(c.outputs))
		if initial.After == nil {
			for _, output := range c.outputs {
				if output.Score > initial.Since {
					page = append(page, output)
				}
			}
		}
		wire := memberSyncWireResponse{UTXOList: page, Since: initial.Since}
		if len(page) > 0 {
			last := page[len(page)-1]
			wire.Since, wire.After = last.Score, last.Outpoint()
		}
		body, _ := json.Marshal(wire)
		return fixedSyncResponse(request, http.StatusOK, string(body))
	}
	var nodeRequest gasp.NodeRequest
	_ = json.NewDecoder(request.Body).Decode(&nodeRequest)
	if nodeRequest.Txid == nil {
		return fixedSyncResponse(request, http.StatusBadRequest, "")
	}
	c.mu.Lock()
	c.nodeCalls[*nodeRequest.Txid]++
	c.mu.Unlock()
	if *nodeRequest.Txid == c.damaged.Txid {
		return fixedSyncResponse(request, http.StatusGone, `{"error":"node permanently unavailable"}`)
	}
	body, _ := json.Marshal(c.valid)
	return fixedSyncResponse(request, http.StatusOK, string(body))
}

func (c *unavailablePageClient) calls(txid chainhash.Hash) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodeCalls[txid]
}

func assertUnavailablePageResult(t *testing.T, store *anvilstorage.Storage, peer string, damaged, valid transaction.Outpoint, tracker *gaspstatus.Tracker) {
	t.Helper()
	topic := memberSyncTestTopic
	if _, err := store.FindOutput(t.Context(), &damaged, &topic, nil, false); err == nil {
		t.Fatal("permanently unavailable output was stored")
	}
	if _, err := store.FindOutput(t.Context(), &valid, &topic, nil, false); err != nil {
		t.Fatalf("serviceable output after refusal was not stored: %v", err)
	}
	warning := memberGASPHealthWarning([]string{peer}, []string{"member"}, tracker)
	if !strings.Contains(warning, "skipped 1 permanently unavailable output") || strings.Contains(warning, "oversize") {
		t.Fatalf("permanent skip warning = %q", warning)
	}
}

func TestPermanentlyUnavailableMemberOutputIsSkippedAndCursorAdvances(t *testing.T) {
	target, store := newMemberSyncEngine(t, true)
	client, valid := newUnavailablePageClient()
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for round := 0; round < 2; round++ {
		if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, logger, tracker); err != nil {
			t.Fatalf("member sync round %d: %v", round+1, err)
		}
	}
	assertUnavailablePageResult(t, store, peer, client.damaged, valid, tracker)
	score, after, err := store.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
	if err != nil || score != 20 || after == nil || !after.Equal(&valid) {
		t.Fatalf("member cursor = %v/%v, %v; want 20/%v", score, after, err, valid.String())
	}
	if calls := client.calls(client.damaged.Txid); calls != 1 {
		t.Fatalf("permanently unavailable output requested %d times, want 1", calls)
	}
}

func TestPermanentlyUnavailableCanonicalOutputIsSkipped(t *testing.T) {
	target, store := newMemberSyncEngine(t, false)
	client, valid := newUnavailablePageClient()
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cursor, err := syncCanonicalGASPPages(t.Context(), target, memberSyncTestTopic, peer, peer+"#cursor", peer, 1, 0, client, logger, tracker)
	if err != nil || cursor != 20 {
		t.Fatalf("canonical sync cursor = %v, %v; want 20", cursor, err)
	}
	if _, err := syncCanonicalGASPPages(t.Context(), target, memberSyncTestTopic, peer, peer+"#cursor", peer, 1, cursor, client, logger, tracker); err != nil {
		t.Fatalf("second canonical sync: %v", err)
	}
	assertUnavailablePageResult(t, store, peer, client.damaged, valid, tracker)
	if calls := client.calls(client.damaged.Txid); calls != 1 {
		t.Fatalf("permanently unavailable canonical output requested %d times, want 1", calls)
	}
}

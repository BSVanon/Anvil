package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type signedSyncHandlerClient struct {
	handler http.Handler
	guard   *routeguard.Guard
}

func (c signedSyncHandlerClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Path == "/member/requestForeignGASPNode" {
		ticketRequest := httptest.NewRequest(http.MethodPost, request.URL.String(), nil)
		ticket, err := c.guard.Begin(httptest.NewRecorder(), ticketRequest, true)
		if err != nil {
			return nil, err
		}
		defer ticket.Close()
		if _, err := ticket.ReadBody(httptest.NewRecorder(), ticketRequest, routeguard.GASPRoute); err != nil {
			return nil, err
		}
		request = request.WithContext(routeguard.WithResponseTicket(request.Context(), ticket))
	}
	return syncHandlerClient{handler: c.handler}.Do(request)
}

func damagedSyncTx(t *testing.T, satoshis uint64) *transaction.Transaction {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	return overlaytest.SpendingTx(t, &transaction.TransactionOutput{Satoshis: satoshis, LockingScript: &lock})
}

func insertBackfillFixture(t *testing.T, store *anvilstorage.Storage, tx *transaction.Transaction, score int64) {
	t.Helper()
	store.SetClock(func() time.Time { return time.Unix(score, 0) })
	if err := store.InsertOutputs(t.Context(), memberSyncTestTopic, tx.TxID(), []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransactionBEEF(t.Context(), tx.TxID(), beef); err != nil {
		t.Fatal(err)
	}
}

func deleteNodeSizeFixture(t *testing.T, db *leveldb.DB, tx *transaction.Transaction) {
	t.Helper()
	proofBytes := 0
	if tx.MerklePath != nil {
		proofBytes = len(tx.MerklePath.Bytes())
	}
	encoded := make([]byte, 16)
	binary.BigEndian.PutUint64(encoded[:8], uint64(len(tx.Bytes())))
	binary.BigEndian.PutUint64(encoded[8:], uint64(proofBytes))
	iter := db.NewIterator(nil, nil)
	var matches [][]byte
	for iter.Next() {
		if bytes.Equal(iter.Value(), encoded) {
			matches = append(matches, bytes.Clone(iter.Key()))
		}
	}
	err := iter.Error()
	iter.Release()
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("fixed node-size fixture records = %d, want 1", len(matches))
	}
	if err := db.Delete(matches[0], nil); err != nil {
		t.Fatal(err)
	}
}

func TestDamagedStoredBEEFBackfillDoesNotStallMemberSync(t *testing.T) {
	root := t.TempDir()
	directory, err := anviloverlay.NewDirectory(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = directory.Close() })
	sourceStore := anvilstorage.New(directory.DB())
	if err := sourceStore.InitializeProvenance(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	headerStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headerStore.Close() })
	overlaytest.SeedFundingBlock(t, headerStore)
	source := engine.NewEngine(&engine.Config{Storage: sourceStore, ChainTracker: headerStore,
		Managers: map[string]engine.TopicManager{memberSyncTestTopic: memberSyncTestManager{}}})

	damaged, valid := damagedSyncTx(t, 1), overlaytest.FundingTx()
	insertBackfillFixture(t, sourceStore, damaged, 10)
	deleteNodeSizeFixture(t, directory.DB(), damaged)
	overlaytest.DamageStoredBEEFForTransaction(t, directory.DB(), damaged.TxID())
	insertBackfillFixture(t, sourceStore, valid, 20)
	if skipped, err := sourceStore.BackfillGASPNodeSizes(t.Context(), nil); err != nil || skipped != 1 {
		t.Fatalf("backfill skipped=%d err=%v, want 1, nil", skipped, err)
	}
	if _, _, err := sourceStore.GASPNodeSize(t.Context(), valid.TxID()); err != nil {
		t.Fatalf("serviceable fixture size: %v", err)
	}

	handlers := v3engine.NewHandlers(source)
	guard := routeguard.New(32<<20, 4, 4, time.Millisecond)
	handlers.Guard = guard
	mux := http.NewServeMux()
	mux.HandleFunc("/member/requestSyncResponse", handlers.MemberRequestSyncResponse)
	mux.HandleFunc("/member/requestForeignGASPNode", handlers.MemberRequestForeignGASPNode)
	target, targetStore := newMemberSyncEngine(t, true)
	tracker := gaspstatus.New(60)
	peer := "http://peer.invalid"
	client := signedSyncHandlerClient{handler: mux, guard: guard}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := syncNamedPeer(t.Context(), target, memberSyncTestTopic, peer, 1, client, &statusSyncClient{status: http.StatusNoContent}, logger, tracker); err != nil {
		t.Fatalf("member sync: %v", err)
	}
	damagedOutpoint := transaction.Outpoint{Txid: *damaged.TxID()}
	validOutpoint := transaction.Outpoint{Txid: *valid.TxID()}
	assertUnavailablePageResult(t, targetStore, peer, damagedOutpoint, validOutpoint, tracker)
	score, after, err := targetStore.GetMemberSyncCursor(t.Context(), peer, memberSyncTestTopic)
	if err != nil || score != 20 || after == nil || !after.Equal(&validOutpoint) {
		t.Fatalf("member cursor = %v/%v, %v; want past both fixtures", score, after, err)
	}
}

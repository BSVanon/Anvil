package v3engine

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// The engine New builds holds detachedStorage, not the store. Callers reach
// the store's extra methods by type assertion on eng.Storage, so each one must
// answer through the wrapper. Before the wrapper passed them through, every
// such assertion failed in production and the member sync cursor, the member
// listing and the public-output marker were never reached.
func TestNew_EngineStorageKeepsTheStoresOptionalMethods(t *testing.T) {
	eng, _ := newTestEngine(t)
	cursors, ok := eng.Storage.(memberCursorStore)
	if !ok {
		t.Fatalf("the engine's storage %T has no member sync cursor", eng.Storage)
	}
	if _, ok := eng.Storage.(memberSyncStorage); !ok {
		t.Fatalf("the engine's storage %T has no member listing", eng.Storage)
	}
	marker, ok := eng.Storage.(publicOutputStore)
	if !ok {
		t.Fatalf("the engine's storage %T has no public-output marker", eng.Storage)
	}
	if _, ok := eng.Storage.(memberScanStorage); !ok {
		t.Fatalf("the engine's storage %T has no bounded member listing", eng.Storage)
	}
	if _, ok := eng.Storage.(gaspNodeSizer); !ok {
		t.Fatalf("the engine's storage %T has no GASP node sizer", eng.Storage)
	}
	after := &transaction.Outpoint{Txid: chainhash.HashH([]byte("cursor")), Index: 3}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A write runs to completion even when the caller's context has ended.
	if err := cursors.UpdateMemberSyncCursor(ctx, "https://peer.invalid", "tm_x", 7, after); err != nil {
		t.Fatalf("UpdateMemberSyncCursor: %v", err)
	}
	score, got, err := cursors.GetMemberSyncCursor(context.Background(), "https://peer.invalid", "tm_x")
	if err != nil || score != 7 || got == nil || !got.Equal(after) {
		t.Fatalf("GetMemberSyncCursor = %v %v %v, want 7 %s", score, got, err, after)
	}
	if err := marker.MakeOutputsPublic(context.Background(), "tm_x", nil); err != nil {
		t.Fatalf("MakeOutputsPublic: %v", err)
	}
	store := eng.Storage.(memberSyncStorage)
	if _, err := store.FindMemberUTXOsForTopic(context.Background(), "tm_x", 0, nil, 10, false); err != nil {
		t.Fatalf("FindMemberUTXOsForTopic: %v", err)
	}
}

// A wrapped store that lacks a method answers an error, not a panic.
func TestDetachedStorage_OptionalMethodMissingOnInner(t *testing.T) {
	wrapper := detachedStorage{inner: failingFindOutputStorage{}}
	if _, _, err := wrapper.GetMemberSyncCursor(context.Background(), "h", "t"); err == nil {
		t.Fatal("GetMemberSyncCursor on a store without it succeeded")
	}
	if err := wrapper.MakeOutputsPublic(context.Background(), "t", nil); err == nil {
		t.Fatal("MakeOutputsPublic on a store without it succeeded")
	}
}

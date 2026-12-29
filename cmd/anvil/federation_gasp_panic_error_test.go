package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestGASPNodeParsePanicKeepsRefusalWithoutIdentifiers(t *testing.T) {
	fixture := newTravFixture(t, 1)
	root := fixture.roots[0]
	marker := "gasp-parse-panic-marker"
	original := gaspTransactionFromHex
	t.Cleanup(func() { gaspTransactionFromHex = original })
	gaspTransactionFromHex = func(string) (*transaction.Transaction, error) {
		panic(marker + " " + root.Txid.String())
	}

	want := gasp.ErrTransactionParsingPanic.Error() + ": string"
	got, err := gaspNodeTxID(strings.Repeat("00", 10))
	if got != nil || !errors.Is(err, gasp.ErrTransactionParsingPanic) || err.Error() != want {
		t.Errorf("parse result = %v, error = %v", got, err)
	}

	capture := testlog.Start(t)
	err, skips := fixture.runStorage(t.Context(), t, fixture.storage)
	if err != nil || skips.mark() != 1 || fixture.storage.finalized[root] {
		t.Fatalf("page returned %v, skipped %d items, finalized root = %t", err, skips.mark(), fixture.storage.finalized[root])
	}
	logs := capture.Finish().Log
	if strings.Contains(logs, marker) || strings.Contains(logs, root.Txid.String()) ||
		!strings.Contains(logs, "GASP page items not admitted") || !strings.Contains(logs, want) {
		t.Fatalf("expected classified page warning with the panic type, got:\n%s", logs)
	}
}

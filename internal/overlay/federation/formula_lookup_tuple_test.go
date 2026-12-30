package federation

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/types"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// refsLookup answers every question with a fixed reference list, as the
// library's lookup service does.
type refsLookup struct {
	engine.LookupService
	refs []types.UTXOReference
}

func (r refsLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{Type: lookup.AnswerTypeFreeform, Result: r.refs}, nil
}

func TestDiscoveryHistoryRemoval(t *testing.T) {
	ctx := t.Context()
	db := newTestDB(t)
	shipStore, slapStore := NewSHIPStorage(db), NewSLAPStorage(db)
	shipLookup := NewSHIPFormulaLookup(ship.NewLookupService(shipStore), shipStore)
	slapLookup := NewSLAPFormulaLookup(slap.NewLookupService(slapStore), slapStore)
	point := &transaction.Outpoint{Index: 1}
	point.Txid[0] = 42
	key := hex.EncodeToString(point.Txid[:])
	require.NoError(t, shipStore.StoreSHIPRecord(ctx, key, 1, "key", "https://peer.test", "tm_x"))
	require.NoError(t, slapStore.StoreSLAPRecord(ctx, key, 1, "key", "https://peer.test", "ls_x"))

	require.NoError(t, shipLookup.OutputNoLongerRetainedInHistory(ctx, point, ship.Topic))
	require.NoError(t, slapLookup.OutputNoLongerRetainedInHistory(ctx, point, ship.Topic))
	shipRecord, err := shipStore.lookupRecord(ctx, key, 1)
	require.NoError(t, err)
	require.Nil(t, shipRecord)
	slapRecord, err := slapStore.lookupRecord(ctx, key, 1)
	require.NoError(t, err)
	require.NotNil(t, slapRecord, "history removal must be scoped to the event topic")

	require.NoError(t, slapLookup.OutputNoLongerRetainedInHistory(ctx, point, slap.Topic))
	require.NoError(t, slapLookup.OutputNoLongerRetainedInHistory(ctx, point, slap.Topic))
	require.NoError(t, shipLookup.OutputNoLongerRetainedInHistory(ctx, point, ship.Topic))
	slapRecord, err = slapStore.lookupRecord(ctx, key, 1)
	require.NoError(t, err)
	require.Nil(t, slapRecord)
}

// TestFormulaLookupKeepsTuplesThatWouldCollideWithoutLengthPrefixes: two
// advertisements whose identity, domain and topic run together to the same
// text when joined by a separator are different tuples, so both are answered.
// The topic and service grammar admits no separator, so the colliding pair is
// seeded in the store directly, not through admission.
func TestFormulaLookupKeepsTuplesThatWouldCollideWithoutLengthPrefixes(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	first, second := advertisementOutputTxid(0xc1), advertisementOutputTxid(0xc2)
	refs := []types.UTXOReference{{Txid: first, OutputIndex: 0}, {Txid: second, OutputIndex: 0}}

	shipStore := NewSHIPStorage(db)
	if err := shipStore.StoreSHIPRecord(ctx, first, 0, "k", "a|3:b", "tm_x"); err != nil {
		t.Fatal(err)
	}
	if err := shipStore.StoreSHIPRecord(ctx, second, 0, "k|a", "3:b", "tm_x"); err != nil {
		t.Fatal(err)
	}
	slapStore := NewSLAPStorage(db)
	if err := slapStore.StoreSLAPRecord(ctx, first, 0, "k", "a|3:b", "ls_x"); err != nil {
		t.Fatal(err)
	}
	if err := slapStore.StoreSLAPRecord(ctx, second, 0, "k|a", "3:b", "ls_x"); err != nil {
		t.Fatal(err)
	}

	for name, svc := range map[string]engine.LookupService{
		"SHIP": NewSHIPFormulaLookup(refsLookup{refs: refs}, shipStore),
		"SLAP": NewSLAPFormulaLookup(refsLookup{refs: refs}, slapStore),
	} {
		answer, err := svc.Lookup(ctx, &lookup.LookupQuestion{Service: "ls_x"})
		if err != nil {
			t.Fatal(err)
		}
		if answer.Type != lookup.AnswerTypeFormula || len(answer.Formulas) != 2 {
			t.Fatalf("%s answered %q with %d formulas, want both tuples: %+v", name, answer.Type, len(answer.Formulas), answer.Formulas)
		}
	}
}

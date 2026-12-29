package lookups

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func umpCompleteFixture(t *testing.T, s *UMPLookupService, tx byte, vout uint32, row string) *transaction.Outpoint {
	t.Helper()
	op := &transaction.Outpoint{Txid: chainhash.Hash{tx}, Index: vout}
	batch := new(leveldb.Batch)
	if row != "" {
		batch.Put(itemKey(umpItemPrefix, &op.Txid, vout), []byte(row))
	}
	batch.Put(umpHashKey(umpPresentationPrefix, "abcd", &op.Txid, vout), nil)
	if err := s.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	return op
}

func TestCompleteLookupUMPSnapshotOrderAndCorruption(t *testing.T) {
	s := newUMPLookup(t)
	row := umpCompleteRow
	first := umpCompleteFixture(t, s, 1, 2, row)
	last := umpCompleteFixture(t, s, 1, 10, row)
	umpCompleteFixture(t, s, 2, 0, "")
	bad := umpCompleteFixture(t, s, 1, 15, "{")
	all, ok := any(s).(interface {
		LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error)
	})
	if !ok {
		t.Fatal("missing complete selection")
	}
	q := &lookup.LookupQuestion{Service: topics.UMPLookupServiceName, Query: []byte(`{"presentationHash":"abcd"}`)}
	ctx := context.Background()
	if _, _, settled, err := all.LookupAll(ctx, q); err == nil || settled {
		t.Fatal("corrupt row was skipped")
	}
	exact := &lookup.LookupQuestion{Service: q.Service, Query: []byte(fmt.Sprintf(`{"outpoint":%q}`, bad.String()))}
	if _, _, settled, err := all.LookupAll(ctx, exact); err == nil || settled {
		t.Fatal("corrupt exact row was accepted")
	}
	if err := s.db.Delete(itemKey(umpItemPrefix, &bad.Txid, bad.Index), nil); err != nil {
		t.Fatal(err)
	}
	got, total, settled, err := all.LookupAll(ctx, q)
	if err != nil || !settled || total != 2 || *got[0].Outpoint != *first || *got[1].Outpoint != *last {
		t.Fatalf("numeric tie or vanished row: %v %d %t %v", got, total, settled, err)
	}
	if _, total, settled, err := all.LookupAll(ctx, exact); err != nil || !settled || total != 0 {
		t.Fatal("clean exact miss did not settle")
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	q.Query = []byte(`{"presentationHash":"empty"}`)
	if _, _, settled, err := all.LookupAll(ctx, q); !errors.Is(err, context.Canceled) || settled {
		t.Fatal("empty scan settled after cancellation")
	}
}

const umpCompleteRow = `{"presentation_hash":"abcd","recovery_hash":"beef","admitted_at":12}`

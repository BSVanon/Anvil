package lookup

import (
	"context"
	"errors"
	"testing"
)

type interruptedReindex struct {
	item ReindexItem
	next int
}

func (i *interruptedReindex) Next(context.Context) (ReindexItem, bool, error) {
	i.next++
	if i.next == 1 {
		return i.item, true, nil
	}
	return ReindexItem{}, false, errors.New("interrupted")
}

func TestInterruptedReindexLeavesNamespaceIncomplete(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "interrupted"})
	if err := service.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := service.MarkDirty(); err != nil {
		t.Fatal(err)
	}
	pendingTx := fixtureTx(t, `{"tag":"B","group":"y","rank":2}`)
	if err := service.PrepareTransitions(pendingTx.TxID(), testIntentToken(1), []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	stamp := int64(100)
	source := &interruptedReindex{item: ReindexItem{
		Transaction: fixtureTx(t, `{"tag":"A","group":"x","rank":1}`), Vout: 0, AdmissionTime: &stamp,
	}}
	if err := service.Reindex(context.Background(), source); err == nil {
		t.Fatal("interrupted reindex succeeded")
	}
	complete, err := service.IsComplete()
	if err != nil || complete {
		t.Fatalf("complete=%v error=%v", complete, err)
	}
	if dirty, err := service.IsDirty(); err != nil || !dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
	assertPendingCount(t, service, 1)
	answers, err := lookupFixture(t, service, `{}`)
	if err != nil || len(answers) != 1 {
		t.Fatalf("partial answers=%v error=%v", answers, err)
	}
}

func TestCompletedReindexClearsDirtyMarker(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "dirty-rebuild"})
	if err := service.MarkDirty(); err != nil {
		t.Fatal(err)
	}
	pendingTx := fixtureTx(t, `{"tag":"B","group":"y","rank":2}`)
	if err := service.PrepareTransitions(pendingTx.TxID(), testIntentToken(1), []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	if err := service.Reindex(context.Background(), &SliceIterator{}); err != nil {
		t.Fatal(err)
	}
	dirty, dirtyErr := service.IsDirty()
	complete, completeErr := service.IsComplete()
	if dirtyErr != nil || completeErr != nil || dirty || !complete {
		t.Fatalf("dirty=%v complete=%v errors=%v/%v", dirty, complete, dirtyErr, completeErr)
	}
	assertPendingCount(t, service, 0)
}

type cancellingReindexEOF struct {
	cancel context.CancelFunc
}

func (s cancellingReindexEOF) Next(context.Context) (ReindexItem, bool, error) {
	s.cancel()
	return ReindexItem{}, false, nil
}

func TestCompleteDeclaredReindexCancellationAtEOF(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "cancelled-rebuild"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := service.Reindex(ctx, cancellingReindexEOF{cancel: cancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled rebuild returned %v", err)
	}
	complete, err := service.IsComplete()
	if err != nil || complete {
		t.Fatalf("complete=%v error=%v", complete, err)
	}
}

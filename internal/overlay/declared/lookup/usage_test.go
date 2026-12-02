package lookup

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestUsageKeyPropertyAcrossNamespaces(t *testing.T) {
	db, _ := fixtureDB(t)
	declaration := fixtureDeclaration()
	services := [2]*LookupService{
		fixtureService(t, db, declaration, Options{Namespace: "property-one"}),
		fixtureService(t, db, declaration, Options{Namespace: "property-two"}),
	}
	txs := []*transaction.Transaction{
		fixtureTx(t, `{"tag":"A","group":"one","rank":1}`),
		fixtureTx(t, `{"tag":"B","group":"two","rank":2}`),
		fixtureTx(t, `{"tag":"C","group":"three","rank":3}`),
	}
	var live [2][3]bool
	random := rand.New(rand.NewSource(37))
	for round := 0; round < 20; round++ {
		for _, action := range random.Perm(5) {
			namespace := random.Intn(len(services))
			other := 1 - namespace
			beforeOther := namespaceDigest(t, db, services[other].namespace)
			slot := random.Intn(len(txs))
			switch action {
			case 0: // admit
				admitUsageFixture(t, services[namespace], txs[slot])
				live[namespace][slot] = true
			case 1: // re-admit the same outpoint
				if !live[namespace][slot] {
					admitUsageFixture(t, services[namespace], txs[slot])
					live[namespace][slot] = true
				}
				admitUsageFixture(t, services[namespace], txs[slot])
			case 2: // spend
				if err := services[namespace].OutputSpent(context.Background(), &engine.OutputSpent{
					Topic: services[namespace].declaration.Manager, Outpoint: usageOutpoint(txs[slot]),
				}); err != nil {
					t.Fatal(err)
				}
				live[namespace][slot] = false
			case 3: // evict
				if err := services[namespace].OutputEvicted(context.Background(), usageOutpoint(txs[slot])); err != nil {
					t.Fatal(err)
				}
				live[namespace][slot] = false
			case 4: // reindex
				items := make([]ReindexItem, 0, len(txs))
				for i, tx := range txs {
					if live[namespace][i] {
						items = append(items, ReindexItem{Transaction: tx})
					}
				}
				if err := services[namespace].Reindex(context.Background(), &SliceIterator{Items: items}); err != nil {
					t.Fatal(err)
				}
			}
			if got := namespaceDigest(t, db, services[other].namespace); !bytes.Equal(got, beforeOther) {
				t.Fatalf("round %d action %d changed other namespace", round, action)
			}
			for i := range services {
				services[i] = fixtureService(t, db, declaration, Options{Namespace: services[i].namespaceString()})
				assertUsageState(t, db, services[i])
			}
		}
	}
}

func TestUsageKeyAvoidsScanAndRecoversWhenMissing(t *testing.T) {
	db, _ := fixtureDB(t)
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-recover"})
	admitUsageFixture(t, service, fixtureTx(t, `{"tag":"A","group":"x","rank":1}`))
	stored := service.StoredBytes()
	if err := db.Put(append(append([]byte(nil), service.primary...), "extra"...), []byte("value"), nil); err != nil {
		t.Fatal(err)
	}
	restarted := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-recover"})
	if restarted.StoredBytes() != stored {
		t.Fatalf("stored bytes=%d, want persisted %d", restarted.StoredBytes(), stored)
	}
	if err := db.Delete(service.usageKey, nil); err != nil {
		t.Fatal(err)
	}
	recovered := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-recover"})
	if want := referenceUsage(t, db, recovered); recovered.StoredBytes() != want {
		t.Fatalf("stored bytes=%d, want recovered %d", recovered.StoredBytes(), want)
	}
	assertUsageState(t, db, recovered)
}

func TestUsageKeyRecoversBadValue(t *testing.T) {
	db, _ := fixtureDB(t)
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-bad"})
	if err := db.Put(append(append([]byte(nil), service.primary...), "record"...), []byte("value"), nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Put(service.usageKey, []byte{1, 2, 3}, nil); err != nil {
		t.Fatal(err)
	}
	recovered := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-bad"})
	assertUsageState(t, db, recovered)
}

func TestUsageKeyWithoutPrimaryRecordsIsRemoved(t *testing.T) {
	for _, test := range []struct {
		name  string
		value []byte
	}{
		{name: "malformed", value: []byte{1, 2, 3}},
		{name: "stale eight byte", value: usageValue(1 << 20)},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, _ := fixtureDB(t)
			service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-no-records"})
			if err := db.Put(service.usageKey, test.value, nil); err != nil {
				t.Fatal(err)
			}
			recovered := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-no-records"})
			if recovered.StoredBytes() != 0 {
				t.Fatalf("stored bytes=%d, want zero", recovered.StoredBytes())
			}
			if _, err := db.Get(recovered.usageKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
				t.Fatalf("usage key error=%v, want absent", err)
			}
		})
	}
}

func TestInterruptedClearRemovesUsageAndFencesWrites(t *testing.T) {
	db, _ := fixtureDB(t)
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-clear"})
	seedFixtureCaptures(t, service, 4097)
	service = fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-clear"})
	ctx := &cancelAfterContext{after: 4096}
	if err := service.clear(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("clear error=%v", err)
	}
	if _, err := db.Get(service.usageKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("usage key error=%v, want absent", err)
	}
	reopened := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-clear"})
	assertUsageState(t, db, reopened)
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	if err := service.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{
		Topic: service.declaration.Manager, OutputIndex: 0, AtomicBEEF: fixtureBEEF(t, tx),
	}); !errors.Is(err, errClearIncomplete) {
		t.Fatalf("admit error=%v", err)
	}
	if err := service.OutputEvicted(context.Background(), usageOutpoint(tx)); !errors.Is(err, errClearIncomplete) {
		t.Fatalf("evict error=%v", err)
	}
}

func TestUsageKeyPreservesQuotaAcrossRestart(t *testing.T) {
	db, path := fixtureDB(t)
	declaration := fixtureDeclaration()
	service := fixtureService(t, db, declaration, Options{Namespace: "usage-quota"})
	admitUsageFixture(t, service, fixtureTx(t, `{"tag":"A","group":"x","rank":1}`))
	quota := service.StoredBytes() + 1
	service.quota = quota
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	db, err = leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := fixtureService(t, db, declaration, Options{Namespace: "usage-quota", TopicMaxBytes: quota})
	err = restarted.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{
		Topic: restarted.declaration.Manager, OutputIndex: 0,
		AtomicBEEF: fixtureBEEF(t, fixtureTx(t, `{"tag":"B","group":"y","rank":2}`)),
	})
	if !errors.Is(err, ErrQuotaExceeded) || restarted.QuotaRefusals() != 1 {
		t.Fatalf("error=%v refusals=%d", err, restarted.QuotaRefusals())
	}
}

func TestRemovingLastRecordRemovesUsageAndNamespace(t *testing.T) {
	db, _ := fixtureDB(t)
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "usage-empty"})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	admitUsageFixture(t, service, tx)
	if err := service.OutputEvicted(context.Background(), usageOutpoint(tx)); err != nil {
		t.Fatal(err)
	}
	iter := db.NewIterator(util.BytesPrefix(service.namespace), nil)
	if iter.First() {
		t.Fatalf("namespace key remains: %q", iter.Key())
	}
	iter.Release()
}

func admitUsageFixture(t testing.TB, service *LookupService, tx *transaction.Transaction) {
	t.Helper()
	if err := service.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{
		Topic: service.declaration.Manager, OutputIndex: 0, AtomicBEEF: fixtureBEEF(t, tx),
	}); err != nil {
		t.Fatal(err)
	}
}

func usageOutpoint(tx *transaction.Transaction) *transaction.Outpoint {
	return &transaction.Outpoint{Txid: *tx.TxID()}
}

func (s *LookupService) namespaceString() string { return string(s.namespace[:len(s.namespace)-1]) }

func referenceUsage(t testing.TB, db *leveldb.DB, service *LookupService) int64 {
	t.Helper()
	var used int64
	for _, prefix := range [][]byte{service.primary, service.index} {
		iter := db.NewIterator(util.BytesPrefix(prefix), nil)
		for iter.Next() {
			used += int64(len(iter.Key()) + len(iter.Value()))
		}
		if err := iter.Error(); err != nil {
			iter.Release()
			t.Fatal(err)
		}
		iter.Release()
	}
	return used
}

func assertUsageState(t testing.TB, db *leveldb.DB, service *LookupService) {
	t.Helper()
	if got, want := service.StoredBytes(), referenceUsage(t, db, service); got != want {
		t.Fatalf("stored bytes=%d, want scan=%d", got, want)
	}
	iter := db.NewIterator(util.BytesPrefix(service.primary), nil)
	hasRecord := iter.First()
	iter.Release()
	value, err := db.Get(service.usageKey, nil)
	if hasRecord && (err != nil || len(value) != 8) {
		t.Fatalf("usage key=%x error=%v, want eight bytes", value, err)
	}
	if !hasRecord && !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("usage key=%x error=%v, want absent", value, err)
	}
}

type cancelAfterContext struct {
	calls int
	after int
}

func (c *cancelAfterContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *cancelAfterContext) Done() <-chan struct{}       { return nil }
func (c *cancelAfterContext) Err() error {
	c.calls++
	if c.calls > c.after {
		return context.Canceled
	}
	return nil
}
func (*cancelAfterContext) Value(any) any { return nil }

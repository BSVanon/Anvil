package lookup

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestSpendRetentionAndEviction(t *testing.T) {
	tests := []struct {
		name   string
		retain bool
		event  func(*LookupService, *transaction.Outpoint) error
		want   int
	}{
		{name: "spend removes", event: func(s *LookupService, op *transaction.Outpoint) error {
			return s.OutputSpent(context.Background(), &engine.OutputSpent{Topic: s.declaration.Manager, Outpoint: op})
		}},
		{name: "spend retains", retain: true, want: 1, event: func(s *LookupService, op *transaction.Outpoint) error {
			return s.OutputSpent(context.Background(), &engine.OutputSpent{Topic: s.declaration.Manager, Outpoint: op})
		}},
		{name: "no longer retained removes", retain: true, event: func(s *LookupService, op *transaction.Outpoint) error {
			return s.OutputNoLongerRetainedInHistory(context.Background(), op, s.declaration.Manager)
		}},
		{name: "eviction removes", retain: true, event: func(s *LookupService, op *transaction.Outpoint) error {
			return s.OutputEvicted(context.Background(), op)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			declaration := fixtureDeclaration()
			if test.retain {
				declaration.Admission.SpentInputs = "retain"
			}
			db, _ := fixtureDB(t)
			defer db.Close()
			service := fixtureService(t, db, declaration, Options{})
			tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
			admitFixture(t, service, tx, 0)
			op := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
			if err := test.event(service, op); err != nil {
				t.Fatal(err)
			}
			answers, err := lookupFixture(t, service, `{}`)
			if err != nil || len(answers) != test.want {
				t.Fatalf("answers=%v error=%v", answers, err)
			}
		})
	}
}

func TestRestartKeepsRecords(t *testing.T) {
	declaration := fixtureDeclaration()
	db, path := fixtureDB(t)
	service := fixtureService(t, db, declaration, Options{})
	admitFixture(t, service, fixtureTx(t, `{"tag":"A","group":"x","rank":1}`), 0)
	wantBytes := service.StoredBytes()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted := fixtureService(t, reopened, declaration, Options{})
	answers, err := lookupFixture(t, restarted, `{}`)
	if err != nil || len(answers) != 1 || restarted.StoredBytes() != wantBytes {
		t.Fatalf("answers=%v bytes=%d/%d error=%v", answers, restarted.StoredBytes(), wantBytes, err)
	}
}

func TestQuotaRefusesFloodWithoutPartialIndex(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{})
	admitFixture(t, service, fixtureTx(t, `{"tag":"A","group":"x","rank":1}`), 0)
	service.quota = service.StoredBytes()
	for i := 0; i < 20; i++ {
		err := service.CheckAdmission()
		if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("flood error=%v", err)
		}
	}
	if service.QuotaRefusals() != 20 {
		t.Fatalf("refusals=%d", service.QuotaRefusals())
	}
	all, err := lookupFixture(t, service, `{}`)
	missing, missingErr := lookupFixture(t, service, `{"tag":"b"}`)
	if err != nil || missingErr != nil || len(all) != 1 || len(missing) != 0 {
		t.Fatalf("all=%v missing=%v errors=%v/%v", all, missing, err, missingErr)
	}
}

func TestIndexWriteDoesNotRefuseAnAlreadyAdmittedOutputAtQuota(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{})
	admitFixture(t, service, fixtureTx(t, `{"tag":"A","group":"x","rank":1}`), 0)
	service.quota = service.StoredBytes()
	if err := service.CheckAdmission(); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("admission check error=%v", err)
	}
	admitFixture(t, service, fixtureTx(t, `{"tag":"B","group":"y","rank":2}`), 0)
	all, err := lookupFixture(t, service, `{}`)
	if err != nil || len(all) != 2 || service.StoredBytes() <= service.quota {
		t.Fatalf("answers=%v bytes=%d quota=%d error=%v", all, service.StoredBytes(), service.quota, err)
	}
}

func TestReindexReproducesLiveBytes(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{
		Now: func() time.Time { panic("stored admission time must not read the wall clock") },
		AdmissionTime: func(_ context.Context, _ string, _ *transaction.Outpoint) (int64, error) {
			return 100, nil
		},
	})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	admitFixture(t, service, tx, 0)
	if err := service.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	want := namespaceDigest(t, db, service.namespace)
	admittedAt := int64(100)
	items := &SliceIterator{Items: []ReindexItem{{Transaction: tx, Vout: 0, AdmissionTime: &admittedAt}}}
	if err := service.Reindex(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	if got := namespaceDigest(t, db, service.namespace); !bytes.Equal(got, want) {
		t.Fatalf("reindexed bytes differ\n got %x\nwant %x", got, want)
	}
}

func namespaceDigest(t *testing.T, db *leveldb.DB, prefix []byte) []byte {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var result []byte
	for iter.Next() {
		result = append(result, iter.Key()...)
		result = append(result, 0xff)
		result = append(result, iter.Value()...)
		result = append(result, 0xfe)
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return result
}

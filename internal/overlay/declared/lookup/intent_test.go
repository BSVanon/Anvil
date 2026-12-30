package lookup

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type countedOwedStorage struct {
	engine.Storage
	record storage.OwedRecord
	reads  int
}

func (s *countedOwedStorage) ReadOwed(storage.OwedPair) (*storage.OwedRecord, error) {
	s.reads++
	return &s.record, nil
}

func (*countedOwedStorage) HasOwed(string, *chainhash.Hash) (bool, error) { return true, nil }

func TestPendingIntentReadsOwedOnce(t *testing.T) {
	for _, phase := range []string{"boot", "reconcile"} {
		t.Run(phase, func(t *testing.T) {
			db, _ := fixtureDB(t)
			defer db.Close()
			decl := fixtureDeclaration()
			winner, loser := testIntentToken(1), testIntentToken(2)
			vouts := []uint32{0, 1, 2}
			store := &countedOwedStorage{record: storage.OwedRecord{Vouts: vouts, Intent: &winner}}
			options := Options{Storage: store}
			svc := fixtureService(t, db, decl, options)
			txid := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`).TxID()
			require.NoError(t, svc.PrepareTransitions(txid, winner, vouts, nil))
			require.NoError(t, svc.PrepareTransitions(txid, loser, vouts, nil))
			if phase == "boot" {
				svc = fixtureService(t, db, decl, options)
			} else {
				require.NoError(t, svc.ReconcileAttempt(loser, nil, nil))
			}
			assertPendingCount(t, svc, len(vouts))
			require.Equal(t, 1, store.reads)
		})
	}
}

func TestNormalAdmissionRetiresPendingIntent(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "normal-intent"})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	token := testIntentToken(1)
	if err := service.PrepareTransitions(tx.TxID(), token, []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	assertPendingCount(t, service, 1)
	admitFixtureAttempt(t, service, tx, 0, token)
	assertPendingCount(t, service, 0)
}

func TestPendingIntentAtBootMarksNamespaceDirty(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	declaration := fixtureDeclaration()
	service := fixtureService(t, db, declaration, Options{Namespace: "crashed-intent"})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	if err := service.PrepareTransitions(tx.TxID(), testIntentToken(1), []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("in-flight dirty=%v error=%v", dirty, err)
	}

	restarted := fixtureService(t, db, declaration, Options{Namespace: "crashed-intent"})
	if dirty, err := restarted.IsDirty(); err != nil || !dirty {
		t.Fatalf("restarted dirty=%v error=%v", dirty, err)
	}
	assertPendingCount(t, restarted, 1)
}

func TestPendingIntentCountTracksOnlyInFlightTransitions(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "bounded-intents"})
	txs := []*transaction.Transaction{
		fixtureTx(t, `{"tag":"A","group":"x","rank":1}`),
		fixtureTx(t, `{"tag":"B","group":"y","rank":2}`),
	}
	for i, tx := range txs {
		if err := service.PrepareTransitions(tx.TxID(), testIntentToken(byte(i+1)), []uint32{0}, nil); err != nil {
			t.Fatal(err)
		}
	}
	assertPendingCount(t, service, len(txs))
	for i, tx := range txs {
		admitFixtureAttempt(t, service, tx, 0, testIntentToken(byte(i+1)))
		assertPendingCount(t, service, len(txs)-i-1)
	}
}

func TestReconcileSubmitWithoutStorageRetiresIntentWithoutDirty(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "aborted-intent"})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	token := testIntentToken(1)
	if err := service.PrepareTransitions(tx.TxID(), token, []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	marked := false
	err := service.ReconcileAttempt(token, func(*transaction.Outpoint, bool) (bool, error) {
		return false, nil
	}, func() { marked = true })
	if err != nil || marked {
		t.Fatalf("error=%v marked=%v", err, marked)
	}
	assertPendingCount(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
}

func TestReconcileStoredSubmitMarksDirtyBeforeRetiringIntent(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "stored-intent"})
	tx := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	token := testIntentToken(1)
	if err := service.PrepareTransitions(tx.TxID(), token, []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	observedPending := -1
	err := service.ReconcileAttempt(token, func(*transaction.Outpoint, bool) (bool, error) {
		return true, nil
	}, func() {
		observedPending, _ = service.PendingIntentCount()
	})
	if err != nil || observedPending != 1 {
		t.Fatalf("error=%v pending when marked=%d", err, observedPending)
	}
	assertPendingCount(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || !dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
}

func TestOverlappingOutpointAdmissionRetiresOnlyItsPendingTransition(t *testing.T) {
	db, _ := fixtureDB(t)
	defer db.Close()
	service := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "overlapping-intents"})
	admission := fixtureTx(t, `{"tag":"A","group":"x","rank":1}`)
	removal := fixtureTx(t, `{"tag":"B","group":"y","rank":2}`)
	outpoint := &transaction.Outpoint{Txid: *admission.TxID(), Index: 0}
	admissionToken, removalToken := testIntentToken(1), testIntentToken(2)
	if err := service.PrepareTransitions(admission.TxID(), admissionToken, []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	if err := service.PrepareTransitions(removal.TxID(), removalToken, nil, []*transaction.Outpoint{outpoint}); err != nil {
		t.Fatal(err)
	}

	admitFixtureAttempt(t, service, admission, 0, admissionToken)
	assertPendingCount(t, service, 1)
	restarted := fixtureService(t, db, fixtureDeclaration(), Options{Namespace: "overlapping-intents"})
	if dirty, err := restarted.IsDirty(); err != nil || !dirty {
		t.Fatalf("restarted dirty=%v error=%v", dirty, err)
	}
}

func testIntentToken(value byte) IntentToken {
	var token IntentToken
	token[0] = value
	return token
}

func admitFixtureAttempt(t testing.TB, service *LookupService, tx *transaction.Transaction, vout uint32, token IntentToken) {
	t.Helper()
	ctx := WithIntentToken(context.Background(), token)
	err := service.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{
		Topic: service.declaration.Manager, OutputIndex: vout, AtomicBEEF: fixtureBEEF(t, tx),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertPendingCount(t *testing.T, service *LookupService, want int) {
	t.Helper()
	got, err := service.PendingIntentCount()
	if err != nil || got != want {
		t.Fatalf("pending=%d want=%d error=%v", got, want, err)
	}
}

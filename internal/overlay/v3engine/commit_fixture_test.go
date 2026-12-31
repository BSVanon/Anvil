package v3engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// stallingStorage sits between the engine's detached view of storage and the
// real store. arm makes the next call to one method run a hold function, so a
// test can let the submit deadline expire while that call is in flight.
// MarkUTXOsAsSpent runs its hold after its write; the other held methods run
// it before they delegate. Every other method passes straight through.
type stallingStorage struct {
	engine.Storage

	mu          sync.Mutex
	method      string
	hold        func()
	afterMethod string
	after       func()
	failTopic   string
	failInsert  bool
}

func (s *stallingStorage) failFindOutputs(topic string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failTopic = topic
}

func (s *stallingStorage) failNextInsert() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failInsert = true
}

func (s *stallingStorage) armAfter(method string, hold func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterMethod, s.after = method, hold
}

// arm makes the next call to method run hold.
func (s *stallingStorage) arm(method string, hold func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.method, s.hold = method, hold
}

func (s *stallingStorage) stallAfterIf(method string) {
	s.mu.Lock()
	hold := s.after
	if s.afterMethod == method {
		s.afterMethod, s.after = "", nil
	} else {
		hold = nil
	}
	s.mu.Unlock()
	if hold != nil {
		hold()
	}
}

// stallIf runs the armed hold, once, if it is armed for method.
func (s *stallingStorage) stallIf(method string) {
	s.mu.Lock()
	hold := s.hold
	if s.method == method {
		s.method, s.hold = "", nil
	} else {
		hold = nil
	}
	s.mu.Unlock()
	if hold != nil {
		hold()
	}
}

// DoesAppliedTransactionExist is the engine's first storage read in a submit.
func (s *stallingStorage) DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error) {
	s.stallIf("DoesAppliedTransactionExist")
	return s.Storage.DoesAppliedTransactionExist(ctx, tx)
}

func (s *stallingStorage) FindOutputs(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spent *bool, includeBEEF bool) ([]*engine.Output, error) {
	s.mu.Lock()
	fail := s.failTopic == topic
	if fail {
		s.failTopic = ""
	}
	s.mu.Unlock()
	if fail {
		return nil, errors.New("injected output read failure")
	}
	return s.Storage.FindOutputs(ctx, outpoints, topic, spent, includeBEEF)
}

// MarkUTXOsAsSpent is the engine's first write in a submit that spends an
// admitted output.
func (s *stallingStorage) MarkUTXOsAsSpent(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error {
	err := s.Storage.MarkUTXOsAsSpent(ctx, outpoints, topic, spendTxid)
	s.stallIf("MarkUTXOsAsSpent")
	return err
}

// InsertOutputs stores one topic's admitted outputs during the commit.
func (s *stallingStorage) InsertOutputs(ctx context.Context, topic string, txid *chainhash.Hash, outputs []uint32, outpointsConsumed []*transaction.Outpoint, beef *transaction.Beef, ancillaryTxids []*chainhash.Hash) error {
	s.stallIf("InsertOutputs")
	s.mu.Lock()
	fail := s.failInsert
	s.failInsert = false
	s.mu.Unlock()
	if fail {
		return errors.New("injected output insert failure")
	}
	err := s.Storage.InsertOutputs(ctx, topic, txid, outputs, outpointsConsumed, beef, ancillaryTxids)
	s.stallAfterIf("InsertOutputs")
	return err
}

// InsertAppliedTransaction is the last write of one topic's commit.
func (s *stallingStorage) InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error {
	s.stallIf("InsertAppliedTransaction")
	return s.Storage.InsertAppliedTransaction(ctx, tx)
}

// stallingEngine is an engine built by New over a stallingStorage that wraps a
// real anvilstorage.Storage. store and the two databases let a test read the
// state a submit left without going through the engine.
type stallingEngine struct {
	eng             *engine.Engine
	stall           *stallingStorage
	store           *anvilstorage.Storage
	storageDB       *leveldb.DB
	lookupDB        *leveldb.DB
	declaredDir     string
	declaredService *declaredlookup.LookupService
}

// newStallingEngine wires the engine as newTestEngine does, with a
// stallingStorage under the engine's view of storage.
func newStallingEngine(t *testing.T) *stallingEngine {
	return newStallingEngineWithBroadcaster(t, nil)
}

func newStallingEngineWithBroadcaster(t *testing.T, broadcaster transaction.Broadcaster) *stallingEngine {
	return newStallingEngineQuota(t, broadcaster, 0)
}

// newStallingEngineQuota is newStallingEngineWithBroadcaster with
// overlay.topic_max_bytes set to quota (0 leaves it off); mutate edits the Config.
func newStallingEngineQuota(t *testing.T, broadcaster transaction.Broadcaster, quota int64, mutate ...func(*Config)) *stallingEngine {
	t.Helper()
	root := t.TempDir()
	open := func(name string) *leveldb.DB {
		db, err := leveldb.OpenFile(filepath.Join(root, name), nil)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	storageDB, lookupDB := open("storage-ldb"), open("lookup-ldb")
	declaredDir := filepath.Join(root, "topics")
	if err := os.MkdirAll(declaredDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(declaredDir, commitDeclaredTopic+".json"), []byte(commitDeclaredJSON), 0o640); err != nil {
		t.Fatal(err)
	}
	hdrStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatalf("open headers store: %v", err)
	}
	t.Cleanup(func() { _ = hdrStore.Close() })
	overlaytest.SeedFundingBlock(t, hdrStore)
	store := anvilstorage.New(storageDB)
	stall := &stallingStorage{Storage: store}
	var declaredService *declaredlookup.LookupService
	cfg := &Config{
		Storage:       store,
		HeadersStore:  hdrStore,
		LookupDB:      lookupDB,
		HostingURL:    "https://anvil.test",
		DeclaredDir:   declaredDir,
		TopicMaxBytes: quota,
		BuiltinTopics: []string{topics.UHRPTopicName, topics.UMPTopicName, topics.KVStoreTopicName, topics.MessageBoxTopicName}, // Lookup writes are faulted independently.
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
			declaredService = services[commitDeclaredService]
		},
		Broadcaster:     broadcaster,
		storageOverride: stall,
	}
	for _, apply := range mutate {
		apply(cfg)
	}
	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("v3engine.New: %v", err)
	}
	return &stallingEngine{eng: eng, stall: stall, store: store, storageDB: storageDB, lookupDB: lookupDB, declaredDir: declaredDir, declaredService: declaredService}
}

// commitTopics are the two topics the spend is submitted to, committed by the
// engine in this order.
const (
	commitDeclaredTopic   = "tm_neutral"
	commitDeclaredService = "ls_neutral"
	commitDeclaredJSON    = `{"anvil_topic":1,"member_match":"exact","manager":"tm_neutral","service":"ls_neutral","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`
)

var commitTopics = []string{commitDeclaredTopic, topics.UHRPTopicName}

// commitFixture is the history the mid-commit tests submit. offer puts a
// neutral declared output at vout 0. spend spends offer:0, re-offers at vout 0 and
// advertises uhrpHash at vout 2, so its submit to commitTopics marks an
// admitted input spent and deletes it, then stores, indexes and records the
// transaction in the neutral declared topic and then in tm_uhrp.
type commitFixture struct {
	offer, spend         *transaction.Transaction
	offerBEEF, spendBEEF []byte
	uhrpHash             string
}

func newCommitFixture(t *testing.T) *commitFixture {
	t.Helper()
	offer := overlaytest.SpendingTx(t, offerOutputs(t, 1_000)...)
	spend := transaction.NewTransaction()
	spend.AddInputFromTx(offer, 0, nil)
	spend.Inputs[0].UnlockingScript = &script.Script{}
	for _, out := range offerOutputs(t, 500) {
		spend.AddOutput(out)
	}
	hash := strings.Repeat("c4", 32)
	spend.AddOutput(uhrpOutput(t, hash))
	return &commitFixture{
		offer:     offer,
		spend:     spend,
		offerBEEF: encodeFixtureBEEF(t, offer, true),
		spendBEEF: encodeFixtureBEEF(t, spend, true),
		uhrpHash:  hash,
	}
}

// offerOutputs returns a neutral declared output worth sats, locked with
// OP_TRUE so the next transaction spends it with an empty unlocking script.
func offerOutputs(t *testing.T, sats uint64) []*transaction.TransactionOutput {
	t.Helper()
	offerScript := script.Script{script.OpTRUE}
	otherScript := script.Script{script.OpFALSE}
	return []*transaction.TransactionOutput{
		{LockingScript: &offerScript, Satoshis: sats},
		{LockingScript: &otherScript, Satoshis: 0},
	}
}

// uhrpOutput returns a BRC-26 UHRP advertisement of the 32-byte hashHex, laid
// out as buildUHRPTaggedBEEF lays it out.
func uhrpOutput(t *testing.T, hashHex string) *transaction.TransactionOutput {
	t.Helper()
	hash, err := hex.DecodeString(hashHex)
	if err != nil || len(hash) != 32 {
		t.Fatalf("bad UHRP hash %q: %v", hashHex, err)
	}
	b := []byte{0x00, 0x6a, byte(len(topics.UHRPProtocolID))}
	b = append(b, topics.UHRPProtocolID...)
	b = append(b, byte(len(hash)))
	b = append(b, hash...)
	for _, field := range []string{"https://example.test/commit", "image/png"} {
		b = append(b, byte(len(field)))
		b = append(b, field...)
	}
	s := script.Script(b)
	return &transaction.TransactionOutput{LockingScript: &s, Satoshis: 0}
}

// admitOffer submits fx.offer to the neutral topic and fails unless vout 0 is admitted.
func admitOffer(t *testing.T, eng *engine.Engine, fx *commitFixture) {
	t.Helper()
	steak, err := Submit(context.Background(), eng, overlay.TaggedBEEF{
		Beef:   fx.offerBEEF,
		Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeCurrent, nil)
	if err != nil {
		t.Fatalf("submit the offer: %v", err)
	}
	if ai := steak[commitDeclaredTopic]; ai == nil || len(ai.OutputsToAdmit) != 1 || ai.OutputsToAdmit[0] != 0 {
		t.Fatalf("the offer's vout 0 was not admitted: %+v", ai)
	}
}

// assertSpendCommitted fails unless fx.spend's submit is fully committed in
// both topics: offer:0 gone from the neutral topic (it was marked spent and
// the declaration retains no spent coins), spend:0 and spend:2 stored and
// unspent, the spend recorded as applied to both topics, and each lookup
// service indexing exactly the new output.
func assertSpendCommitted(t *testing.T, se *stallingEngine, fx *commitFixture) {
	t.Helper()
	ctx := context.Background()
	neutral, uhrp := commitDeclaredTopic, topics.UHRPTopicName
	spent := &transaction.Outpoint{Txid: *fx.offer.TxID(), Index: 0}
	reoffer := &transaction.Outpoint{Txid: *fx.spend.TxID(), Index: 0}
	advert := &transaction.Outpoint{Txid: *fx.spend.TxID(), Index: 2}

	if out, err := se.store.FindOutput(ctx, spent, &neutral, nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("the spent offer %s is still stored: %+v, %v", spent, out, err)
	}
	for _, c := range []struct {
		op    *transaction.Outpoint
		topic string
	}{{reoffer, neutral}, {advert, uhrp}} {
		out, err := se.store.FindOutput(ctx, c.op, &c.topic, nil, false)
		if err != nil || out == nil || out.Spent {
			t.Errorf("%s in %s: want a stored unspent output, got %+v, %v", c.op, c.topic, out, err)
		}
		applied, err := se.store.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: fx.spend.TxID(), Topic: c.topic})
		if err != nil || !applied {
			t.Errorf("the spend is not recorded as applied to %s: %v, %v", c.topic, applied, err)
		}
	}
	uhrpQuery, err := json.Marshal(topics.UHRPLookupQuery{ContentHash: fx.uhrpHash})
	if err != nil {
		t.Fatalf("marshal UHRP query: %v", err)
	}
	assertIndexes(t, se.eng, commitDeclaredService, []byte(`{}`), reoffer)
	assertIndexes(t, se.eng, topics.UHRPLookupServiceName, uhrpQuery, advert)
}

// assertIndexes fails unless the registered lookup service answers query with
// exactly want.
func assertIndexes(t *testing.T, eng *engine.Engine, service string, query []byte, want *transaction.Outpoint) {
	t.Helper()
	svc, ok := eng.GetLookupService(service)
	if !ok {
		t.Fatalf("no lookup service %s", service)
	}
	answer, err := svc.Lookup(context.Background(), &lookup.LookupQuestion{Service: service, Query: query})
	if err != nil {
		t.Errorf("%s lookup: %v", service, err)
		return
	}
	var got []string
	for _, f := range answer.Formulas {
		got = append(got, f.Outpoint.String())
	}
	if len(got) != 1 || got[0] != want.String() {
		t.Errorf("%s indexes %v, want only %s", service, got, want)
	}
}

// dbDigest summarises every key and value in db: two digests are equal only
// when the database holds exactly the same records.
func dbDigest(t *testing.T, db *leveldb.DB) string {
	t.Helper()
	h := sha256.New()
	it := db.NewIterator(nil, nil)
	defer it.Release()
	n := 0
	for it.Next() {
		for _, b := range [][]byte{it.Key(), it.Value()} {
			_, _ = h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(b))))
			_, _ = h.Write(b)
		}
		n++
	}
	if err := it.Error(); err != nil {
		t.Fatalf("iterate database: %v", err)
	}
	return fmt.Sprintf("%d records, sha256 %x", n, h.Sum(nil))
}

// stateDigest is dbDigest over the store's and the lookup services' databases.
func stateDigest(t *testing.T, se *stallingEngine) string {
	t.Helper()
	return "store " + dbDigest(t, se.storageDB) + "; lookups " + dbDigest(t, se.lookupDB)
}

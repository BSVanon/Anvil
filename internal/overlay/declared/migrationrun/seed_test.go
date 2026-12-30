package migrationrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type seedFixture struct {
	dataDir string
	db      *leveldb.DB
	store   *anvilstorage.Storage
}

func newSeedFixture(t testing.TB) *seedFixture {
	t.Helper()
	dataDir := t.TempDir()
	db, err := leveldb.OpenFile(filepath.Join(dataDir, "overlay"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &seedFixture{dataDir: dataDir, db: db, store: anvilstorage.New(db)}
}

func (f *seedFixture) options(upgrade bool) SeedOptions {
	return SeedOptions{DataDir: f.dataDir, OverlayExisted: upgrade, Store: f.store, DB: f.db, TopicMaxBytes: 256 << 20}
}

func TestSeedFreshDirectoryWritesOnlyMarker(t *testing.T) {
	fixture := newSeedFixture(t)
	result, err := Seed(context.Background(), fixture.options(false))
	if err != nil || !result.Ran || result.Upgrade {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(MarkerPath(fixture.dataDir)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(fixture.dataDir, "topics"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("fresh directory has %d declarations", len(entries))
	}
}

func TestSeedUpgradeIndexesProtectedOutputsAndRunsOnlyOnce(t *testing.T) {
	fixture := newSeedFixture(t)
	declarations := migrationDeclarations(t)
	outpoints := make(map[string]*transaction.Outpoint)
	for pair, declaration := range declarations {
		outpoints[pair] = seedRecordedOutput(t, fixture.store, pair, declaration, pair == "listing", time.Unix(1_700_000_000, 0))
	}
	legacy := map[string][]byte{
		"lk_dexswap:item:legacy":    []byte("offer"),
		"lk_ordlock:item:legacy":    []byte("listing"),
		"lk_ordlockbuy:item:legacy": []byte("vault"),
	}
	for key, value := range legacy {
		if err := fixture.db.Put([]byte(key), value, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.store.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	result, err := Seed(context.Background(), fixture.options(true))
	if err != nil || !result.Ran || !result.Upgrade || len(result.ReindexFailures) != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	assertSeedFiles(t, fixture.dataDir)
	for key, want := range legacy {
		got, err := fixture.db.Get([]byte(key), nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("legacy key %q=%q err=%v, want %q", key, got, err, want)
		}
	}
	services := bootSeededEngine(t, fixture)
	assertQueryCount(t, services["offer"], declarations["offer"].Service, `{"list":"all"}`, 1)
	assertQueryCount(t, services["listing"], declarations["listing"].Service, `{}`, 0)
	assertQueryCount(t, services["vault"], declarations["vault"].Service, `{}`, 1)
	if _, present, err := services["vault"].CompatibilityMetadata(outpoints["vault"]); err != nil || !present {
		t.Fatalf("vault compatibility present=%v err=%v", present, err)
	}

	beforeDigest := namespaceDigest(t, fixture.db, declarations)
	beforeTimes := declarationTimes(t, fixture.dataDir, declarations)
	second, err := Seed(context.Background(), fixture.options(true))
	if err != nil || second.Ran {
		t.Fatalf("second result=%+v err=%v", second, err)
	}
	if got := namespaceDigest(t, fixture.db, declarations); got != beforeDigest {
		t.Fatal("second boot changed declared namespace bytes")
	}
	if got := declarationTimes(t, fixture.dataDir, declarations); !equalTimes(got, beforeTimes) {
		t.Fatal("second boot changed declaration mtimes")
	}

	removed := filepath.Join(fixture.dataDir, "topics", declarations["offer"].Manager+".json")
	if err := os.Remove(removed); err != nil {
		t.Fatal(err)
	}
	if _, err := Seed(context.Background(), fixture.options(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed declaration was seeded again: %v", err)
	}
	if got := namespaceDigest(t, fixture.db, declarations); got != beforeDigest {
		t.Fatal("removal changed namespace before prune")
	}
}

func TestSeedInterruptedBeforeMarkerRepeatsToIdenticalState(t *testing.T) {
	interrupted := newSeedFixture(t)
	declaration := migrationDeclarations(t)["offer"]
	seedRecordedOutput(t, interrupted.store, "offer", declaration, false, time.Unix(1_700_000_100, 0))
	beforeMarkerWrite = func() error { return errors.New("simulated interruption") }
	t.Cleanup(func() { beforeMarkerWrite = nil })
	if _, err := Seed(context.Background(), interrupted.options(true)); err == nil {
		t.Fatal("interrupted seed succeeded")
	}
	if _, err := os.Stat(MarkerPath(interrupted.dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker exists after interruption: %v", err)
	}
	beforeMarkerWrite = nil
	if _, err := Seed(context.Background(), interrupted.options(true)); err != nil {
		t.Fatal(err)
	}

	uninterrupted := newSeedFixture(t)
	seedRecordedOutput(t, uninterrupted.store, "offer", declaration, false, time.Unix(1_700_000_100, 0))
	if _, err := Seed(context.Background(), uninterrupted.options(true)); err != nil {
		t.Fatal(err)
	}
	if got, want := databaseDigest(t, interrupted.db), databaseDigest(t, uninterrupted.db); got != want {
		t.Fatalf("repeated state digest=%x, uninterrupted=%x", got, want)
	}
}

func TestSeedUnreadableOutputIsSkippedAndBootReportsIncompleteIndex(t *testing.T) {
	fixture := newSeedFixture(t)
	declaration := migrationDeclarations(t)["offer"]
	tx := transaction.NewTransaction()
	locking := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &locking, Satoshis: 1})
	if err := fixture.store.InsertOutputs(context.Background(), declaration.Manager, tx.TxID(), []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	result, err := Seed(context.Background(), fixture.options(false))
	if err != nil || result.ReindexSkipped != 1 || len(result.ReindexFailures) != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(MarkerPath(fixture.dataDir)); err != nil {
		t.Fatal(err)
	}
	suggested := bootSuggested(t, fixture)
	if !suggested[declaration.Manager] {
		t.Fatalf("reindex_suggested=%v", suggested)
	}
}

func migrationDeclarations(t testing.TB) map[string]*declared.Declaration {
	t.Helper()
	files := map[string]string{"offer": "tm_dex_swap.json", "listing": "tm_ordlock_listings.json", "vault": "tm_ordlock_buy_vaults.json"}
	result := make(map[string]*declared.Declaration, len(files))
	for pair, name := range files {
		data, err := migrationdata.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		result[pair], err = declared.Parse(data)
		if err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func seedRecordedOutput(t testing.TB, store *anvilstorage.Storage, pair string, declaration *declared.Declaration, spent bool, stamp time.Time) *transaction.Outpoint {
	t.Helper()
	files, err := differential.Load(filepath.Join("..", "testdata", "differential"))
	if err != nil {
		t.Fatal(err)
	}
	record := files[pair].Records[0]
	tx := transaction.NewTransaction()
	for _, output := range record.Outputs {
		locking := script.Script(output.Script)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return stamp })
	if err := store.InsertOutputs(context.Background(), declaration.Manager, tx.TxID(), []uint32{record.Vout}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: record.Vout}
	if spent {
		spend := chainhash.Hash{1}
		if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{outpoint}, declaration.Manager, &spend); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertAppliedTransaction(context.Background(), &overlay.AppliedTransaction{Topic: declaration.Manager, Txid: tx.TxID()}); err != nil {
		t.Fatal(err)
	}
	return outpoint
}

func bootSeededEngine(t testing.TB, fixture *seedFixture) map[string]*declaredlookup.LookupService {
	t.Helper()
	services := make(map[string]*declaredlookup.LookupService)
	declarations := migrationDeclarations(t)
	byService := make(map[string]string, len(declarations))
	for pair, declaration := range declarations {
		byService[declaration.Service] = pair
	}
	bootEngine(t, fixture, func(_ []declared.Loaded, _ []declared.Refused, loaded map[string]*declaredlookup.LookupService, _ map[string]bool) {
		for service, item := range loaded {
			services[byService[service]] = item
		}
	})
	return services
}

func bootSuggested(t testing.TB, fixture *seedFixture) map[string]bool {
	t.Helper()
	var suggested map[string]bool
	bootEngine(t, fixture, func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, got map[string]bool) {
		suggested = got
	})
	return suggested
}

func bootEngine(t testing.TB, fixture *seedFixture, callback func([]declared.Loaded, []declared.Refused, map[string]*declaredlookup.LookupService, map[string]bool)) {
	t.Helper()
	headerStore, err := headers.NewTestStore(filepath.Join(fixture.dataDir, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	defer headerStore.Close()
	if _, err := v3engine.New(&v3engine.Config{
		Storage: fixture.store, HeadersStore: headerStore, LookupDB: fixture.db,
		DeclaredDir: filepath.Join(fixture.dataDir, "topics"), BuiltinTopics: []string{}, OnDeclaredLoad: callback,
	}); err != nil {
		t.Fatal(err)
	}
}

func assertQueryCount(t testing.TB, service *declaredlookup.LookupService, name, queryJSON string, want int) {
	t.Helper()
	if service == nil {
		t.Fatal("declared service was not loaded")
	}
	answer, err := service.Lookup(context.Background(), &lookup.LookupQuestion{Service: name, Query: []byte(queryJSON)})
	if err != nil || len(answer.Formulas) != want {
		t.Fatalf("lookup count=%d err=%v, want %d", len(answer.Formulas), err, want)
	}
}

func assertSeedFiles(t testing.TB, dataDir string) {
	t.Helper()
	declarations := migrationDeclarations(t)
	for _, declaration := range declarations {
		if _, err := os.Stat(filepath.Join(dataDir, "topics", declaration.Manager+".json")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(MarkerPath(dataDir)); err != nil {
		t.Fatal(err)
	}
}

func namespaceDigest(t testing.TB, db *leveldb.DB, declarations map[string]*declared.Declaration) [32]byte {
	t.Helper()
	hash := sha256.New()
	managers := make([]string, 0, len(declarations))
	for _, declaration := range declarations {
		managers = append(managers, declaration.Manager)
	}
	sort.Strings(managers)
	for _, manager := range managers {
		iter := db.NewIterator(util.BytesPrefix([]byte(v3engine.DeclaredManagerNamespace(manager))), nil)
		for iter.Next() {
			hash.Write(iter.Key())
			hash.Write(iter.Value())
		}
		if err := iter.Error(); err != nil {
			t.Fatal(err)
		}
		iter.Release()
	}
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}

func databaseDigest(t testing.TB, db *leveldb.DB) [32]byte {
	t.Helper()
	hash := sha256.New()
	iter := db.NewIterator(nil, nil)
	for iter.Next() {
		hash.Write(iter.Key())
		hash.Write(iter.Value())
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	iter.Release()
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}

func declarationTimes(t testing.TB, dataDir string, declarations map[string]*declared.Declaration) map[string]time.Time {
	t.Helper()
	result := make(map[string]time.Time, len(declarations))
	for _, declaration := range declarations {
		info, err := os.Stat(filepath.Join(dataDir, "topics", declaration.Manager+".json"))
		if err != nil {
			t.Fatal(err)
		}
		result[declaration.Manager] = info.ModTime()
	}
	return result
}

func equalTimes(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if !value.Equal(b[key]) {
			return false
		}
	}
	return true
}

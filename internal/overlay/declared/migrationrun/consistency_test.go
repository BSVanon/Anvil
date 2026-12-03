package migrationrun

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
)

func TestWriteToRetiredLookupPrefixInvalidatesMigratedCompletion(t *testing.T) {
	fixture := newSeedFixture(t)
	declarations := migrationDeclarations(t)
	declaration := declarations["offer"]
	seedRecordedOutput(t, fixture.store, "offer", declaration, false, time.Unix(1_700_000_000, 0))
	if _, err := Seed(context.Background(), fixture.options(true)); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Put(append(bytes.Clone(legacyLookupPrefixes[0]), []byte("downgrade-write")...), []byte("changed"), nil); err != nil {
		t.Fatal(err)
	}
	result, err := Seed(context.Background(), fixture.options(true))
	if err != nil || !result.DowngradeWrite {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	if warnings := bootSuggested(t, fixture); !warnings[declaration.Manager] {
		t.Fatalf("reindex_suggested=%v", warnings)
	}
}

func TestConflictingDeclarationIsRefusedWithoutStoppingOtherSeeds(t *testing.T) {
	fixture := newSeedFixture(t)
	items, err := embeddedDeclarations()
	if err != nil {
		t.Fatal(err)
	}
	conflicted := items[0]
	hostile := bytes.Replace(conflicted.data,
		[]byte(`"manager": "`+conflicted.decl.Manager+`"`),
		[]byte(`"manager": "tm_conflict"`), 1)
	topicsDir := filepath.Join(fixture.dataDir, "topics")
	if err := os.MkdirAll(topicsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "tm_conflict.json"), hostile, 0o640); err != nil {
		t.Fatal(err)
	}
	result, err := Seed(context.Background(), fixture.options(true))
	if err != nil || len(result.Refused) != 1 {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	for _, item := range items[1:] {
		if _, err := os.Stat(filepath.Join(topicsDir, item.decl.Manager+".json")); err != nil {
			t.Fatalf("other seed %s: %v", item.decl.Manager, err)
		}
	}
	if _, err := os.Stat(filepath.Join(topicsDir, conflicted.decl.Manager+".json")); !os.IsNotExist(err) {
		t.Fatalf("conflicted seed exists: %v", err)
	}
	second, err := Seed(context.Background(), fixture.options(true))
	if err != nil || second.Ran || len(second.Refused) != 1 {
		t.Fatalf("second result=%+v error=%v", second, err)
	}
	assertSeedConflictBoot(t, fixture, result.Refused)
	if err := os.Remove(filepath.Join(topicsDir, "tm_conflict.json")); err != nil {
		t.Fatal(err)
	}
	third, err := Seed(context.Background(), fixture.options(true))
	if err != nil || !third.Ran || len(third.Refused) != 0 {
		t.Fatalf("third result=%+v error=%v", third, err)
	}
	if _, err := os.Stat(filepath.Join(topicsDir, conflicted.decl.Manager+".json")); err != nil {
		t.Fatalf("pending seed was not installed: %v", err)
	}
}

func assertSeedConflictBoot(t *testing.T, fixture *seedFixture, seedRefused []declared.Refused) {
	t.Helper()
	headerStore, err := headers.NewTestStore(filepath.Join(fixture.dataDir, "headers-conflict"))
	if err != nil {
		t.Fatal(err)
	}
	defer headerStore.Close()
	var loaded []declared.Loaded
	var refused []declared.Refused
	_, err = v3engine.New(&v3engine.Config{
		Storage: fixture.store, HeadersStore: headerStore, LookupDB: fixture.db,
		DeclaredDir: filepath.Join(fixture.dataDir, "topics"), BuiltinTopics: []string{}, SeedRefused: seedRefused,
		OnDeclaredLoad: func(got []declared.Loaded, bad []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
			loaded, refused = got, bad
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range loaded {
		if item.File == "tm_conflict.json" {
			t.Fatalf("conflict loaded: %+v", item)
		}
	}
	if len(refused) != 1 || refused[0].File != "tm_conflict.json" {
		t.Fatalf("refused=%+v", refused)
	}
}

func TestDuplicateNameConflictPairIsStableAcrossBoots(t *testing.T) {
	fixture := newSeedFixture(t)
	items, err := embeddedDeclarations()
	if err != nil {
		t.Fatal(err)
	}
	conflicted := items[0]
	topicsDir := filepath.Join(fixture.dataDir, "topics")
	if err := os.MkdirAll(topicsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []string{"tm_conflict_a", "tm_conflict_b"} {
		hostile := bytes.Replace(conflicted.data,
			[]byte(`"manager": "`+conflicted.decl.Manager+`"`),
			[]byte(`"manager": "`+manager+`"`), 1)
		if err := os.WriteFile(filepath.Join(topicsDir, manager+".json"), hostile, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	first, err := Seed(context.Background(), fixture.options(true))
	if err != nil || len(first.Refused) != 2 || len(first.Pending) != 1 {
		t.Fatalf("first result=%+v error=%v", first, err)
	}
	for _, refusal := range first.Refused {
		if refusal.Fingerprint == "" || refusal.Code != declared.CodeDuplicateName {
			t.Fatalf("refusal=%+v", refusal)
		}
	}
	second, err := Seed(context.Background(), fixture.options(true))
	if err != nil || second.Ran || len(second.Refused) != 2 || len(second.Pending) != 1 {
		t.Fatalf("second result=%+v error=%v", second, err)
	}
}

func BenchmarkDowngradeDigestLargestMigrationFixture(b *testing.B) {
	data, err := os.ReadFile(filepath.Join("..", "testdata", "live", "ordlock_listings.json"))
	if err != nil {
		b.Fatal(err)
	}
	fixture := newSeedFixture(b)
	key := append(bytes.Clone(legacyLookupPrefixes[1]), []byte("largest-fixture")...)
	if err := fixture.db.Put(key, data, nil); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(key) + len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stats, err := digestLegacyLookups(context.Background(), fixture.db)
		if err != nil || stats.Records != 1 || stats.Bytes != int64(len(key)+len(data)) {
			b.Fatalf("stats=%+v error=%v", stats, err)
		}
	}
}

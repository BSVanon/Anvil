package lookup

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestMigratedDeclaredLookupStopsAtSharedResultLimit(t *testing.T) {
	file := loadMigrationVectors(t)["offer"]
	declaration := loadMigrationDeclaration(t, migrationPairs["offer"].file)
	// Force the migrated declaration through the shared answer clamp rather
	// than the primary-key scan's equivalent early-stop optimization.
	declaration.Lookup.Order.Mode = "admitted_desc"
	declaration.Lookup.Order.Tie = "primary_key_lex"
	manager := admission.NewTopicManager(declaration)
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "lookup"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service, err := New(declaration, db, manager, Options{Namespace: "shared-result-limit"})
	if err != nil {
		t.Fatal(err)
	}
	captures := extractMigrationRecord(t, manager, file.Records[0])
	batch := new(leveldb.Batch)
	for i := 0; i < peerhygiene.MaxLookupOutputs+1; i++ {
		appendGeneratedRecord(t, batch, service, i, captures)
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}

	answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{
		Service: declaration.Service,
		Query:   json.RawMessage(`{"list":"all"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(answer.Formulas); got != peerhygiene.MaxLookupOutputs {
		t.Fatalf("lookup returned %d outputs, want shared limit %d", got, peerhygiene.MaxLookupOutputs)
	}
}

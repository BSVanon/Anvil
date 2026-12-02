package lookup

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestMigrationTokenSelectorsProbeSparseIndexes(t *testing.T) {
	vectors := loadMigrationVectors(t)
	for _, pairName := range []string{"listing", "vault"} {
		pairName := pairName
		pair := migrationPairs[pairName]
		t.Run(pairName, func(t *testing.T) {
			declaration := loadMigrationDeclaration(t, pair.file)
			manager := admission.NewTopicManager(declaration)
			file := vectors[pairName]
			matching, nonmatching, token := distinctMigrationTokenCaptures(t, declaration, manager, file.Records)
			db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "sparse"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			service, err := New(declaration, db, manager, Options{Namespace: "migration-sparse"})
			if err != nil {
				t.Fatal(err)
			}
			batch := new(leveldb.Batch)
			for i := 0; i < 100001; i++ {
				captures := nonmatching
				if i < 3 {
					captures = matching
				}
				appendGeneratedRecord(t, batch, service, i, captures)
			}
			if err := db.Write(batch, nil); err != nil {
				t.Fatal(err)
			}
			for _, value := range []string{token, strings.ToUpper(token)} {
				body, _ := json.Marshal(map[string]string{"tokenId": value})
				answer, err := service.Lookup(context.Background(), &lookup.LookupQuestion{Service: declaration.Service, Query: body})
				if err != nil {
					t.Fatalf("token %q: %v", value, err)
				}
				if len(answer.Formulas) != 3 {
					t.Fatalf("token %q returned %d records, want 3", value, len(answer.Formulas))
				}
			}
		})
	}
}

func distinctMigrationTokenCaptures(t testing.TB, declaration *declared.Declaration, manager *admission.TopicManager, records []differential.Record) (declared.Captures, declared.Captures, string) {
	t.Helper()
	var matching, nonmatching declared.Captures
	var token string
	for _, record := range records {
		captures := extractMigrationRecord(t, declaration, manager, record)
		value, present := captures.Get("token_id")
		if !present {
			continue
		}
		if token == "" {
			token, matching = value.Text, captures
		} else if value.Text != token {
			return matching, captures, token
		}
	}
	t.Fatal("fixture does not contain two distinct token IDs")
	return matching, nonmatching, token
}

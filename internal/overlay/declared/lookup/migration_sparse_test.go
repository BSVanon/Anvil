package lookup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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
	recorded := loadMigrationSparseRecorded(t)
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
			for i := 0; i < recorded.Records; i++ {
				captures := nonmatching
				if i < recorded.MatchingRecords {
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
				ordered := make([]string, 0, len(answer.Formulas))
				for _, formula := range answer.Formulas {
					ordered = append(ordered, formula.Outpoint.Txid.String()+":"+strconv.FormatUint(uint64(formula.Outpoint.Index), 10))
				}
				encoded, _ := json.Marshal(ordered)
				digest := sha256.Sum256(encoded)
				want := recorded.Compiled.Listing
				if pairName == "vault" {
					want = recorded.Compiled.Vault
				}
				if len(ordered) != want.Count || hex.EncodeToString(digest[:]) != want.SHA256 {
					t.Fatalf("token %q count/hash=%d/%x, compiled record=%d/%s", value, len(ordered), digest, want.Count, want.SHA256)
				}
			}
		})
	}
}

type migrationSparseAnswer struct {
	ID     string `json:"id"`
	Count  int    `json:"count"`
	SHA256 string `json:"sha256"`
}

type migrationSparseRecord struct {
	Schema          int `json:"schema"`
	Records         int `json:"records"`
	MatchingRecords int `json:"matching_records"`
	Compiled        struct {
		Listing migrationSparseAnswer `json:"listing"`
		Vault   migrationSparseAnswer `json:"vault"`
	} `json:"compiled"`
}

func loadMigrationSparseRecorded(t testing.TB) migrationSparseRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "live", "sparse_token_selectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded migrationSparseRecord
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Schema != 1 || recorded.Records != 100001 || recorded.MatchingRecords != 3 {
		t.Fatalf("unexpected sparse record: %+v", recorded)
	}
	return recorded
}

func distinctMigrationTokenCaptures(t testing.TB, declaration *declared.Declaration, manager *admission.TopicManager, records []differential.Record) (declared.Captures, declared.Captures, string) {
	t.Helper()
	var matching, nonmatching declared.Captures
	var token string
	for _, record := range records {
		captures := extractMigrationRecord(t, manager, record)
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

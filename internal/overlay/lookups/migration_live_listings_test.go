package lookups

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type migrationLiveListingRecord struct {
	tx       *transaction.Transaction
	vout     uint32
	outpoint *transaction.Outpoint
	metadata json.RawMessage
	seconds  int64
}

func migrationLiveListingQueries() []migrationLiveQuery {
	return []migrationLiveQuery{
		{"all-default", `{}`}, {"all-limit-500", `{"limit":500}`}, {"all-limit-5", `{"limit":5}`},
		{"all-offset-5", `{"limit":5,"offset":5}`}, {"all-offset-past-end", `{"limit":5,"offset":10000}`},
		{"token-lower", `{"tokenId":"` + liveListedID + `"}`}, {"token-upper", `{"tokenId":"` + strings.ToUpper(liveListedID) + `"}`},
		{"token-page", `{"tokenId":"` + liveListedID + `","limit":2,"offset":1}`}, {"tick-empty", `{"tick":"blaster"}`},
		{"cancel-majority", `{"cancelAddress":"1JpvAzE1Ymw5SWmA9rEJjgnic2VH3u8YXb"}`},
		{"cancel-minority", `{"cancelAddress":"1Q42s7YRyoAfvY3hh3FAdFwp5KkbN4vt65"}`},
		{"cancel-and-token", `{"cancelAddress":"1JpvAzE1Ymw5SWmA9rEJjgnic2VH3u8YXb","tokenId":"` + liveListedID + `"}`},
	}
}

func migrationLiveListingRecords(t testing.TB, corpus migrationLiveListingCorpus, metadata []json.RawMessage) []migrationLiveListingRecord {
	t.Helper()
	declaration := migrationLiveDeclaration(t, "tm_ordlock_listings.json")
	manager := admission.NewTopicManager(declaration)
	records := make([]migrationLiveListingRecord, 0, len(metadata))
	metadataIndex := 0
	for _, item := range corpus.Items {
		tx, err := transaction.NewTransactionFromBytes(migrationLiveHex(t, item.RawTxHex))
		if err != nil || tx.TxID().String() != item.Txid {
			t.Fatalf("transaction %s: %v", item.Txid, err)
		}
		for vout := range tx.Outputs {
			_, ok, err := manager.Extract(context.Background(), tx, uint32(vout))
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				continue
			}
			compiledMetadata := migrationLiveMetadataAt(t, metadata, &metadataIndex)
			records = append(records, migrationLiveListingRecord{
				tx: tx, vout: uint32(vout), outpoint: migrationLiveOutpoint(tx, uint32(vout)),
				metadata: compiledMetadata, seconds: migrationLiveAdmissionSecond(t, compiledMetadata),
			})
		}
	}
	migrationLiveCheckMetadataCount(t, metadataIndex, metadata)
	return records
}

func migrationLiveSeedDeclaredListings(t testing.TB, service *declaredlookup.LookupService, records []migrationLiveListingRecord) []*transaction.Outpoint {
	t.Helper()
	items := make([]declaredlookup.ReindexItem, 0, len(records))
	for _, record := range records {
		seconds := record.seconds
		items = append(items, declaredlookup.ReindexItem{Transaction: record.tx, Vout: record.vout, AdmissionTime: &seconds})
	}
	if err := service.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: items}); err != nil {
		t.Fatal(err)
	}
	outpoints := make([]*transaction.Outpoint, 0, len(records))
	for _, record := range records {
		migrationLiveAssertCompatibility(t, service, record.outpoint, record.metadata)
		outpoints = append(outpoints, record.outpoint)
	}
	return outpoints
}

func TestMigrationDeclaredLiveListingAnswersMatchCompiledRecord(t *testing.T) {
	var corpus migrationLiveListingCorpus
	loadMigrationLiveJSON(t, "ordlock_listings.json", &corpus)
	metadata := migrationLiveMetadataBytes(t, corpus.Compiled.Compatibility)
	records := migrationLiveListingRecords(t, corpus, metadata)
	if len(corpus.Items) != corpus.Compiled.Admission.Transactions || len(records) != corpus.Compiled.Admission.AdmittedOutputs {
		t.Fatalf("transactions=%d records=%d, recorded %d/%d", len(corpus.Items), len(records), corpus.Compiled.Admission.Transactions, corpus.Compiled.Admission.AdmittedOutputs)
	}
	path := filepath.Join(t.TempDir(), "declared")
	db := openMigrationLiveDB(t, path)
	declaration := migrationLiveDeclaration(t, "tm_ordlock_listings.json")
	service := newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-listings")
	outpoints := migrationLiveSeedDeclaredListings(t, service, records)
	queries := migrationLiveListingQueries()
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.Initial)
	migrationLiveSpendEvict(t, service, declaration.Manager, outpoints)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.AfterSpendEvict)
	if corpus.Compiled.Lifecycle.SpentRemoved != 1 || corpus.Compiled.Lifecycle.EvictedRemoved != 1 || corpus.Compiled.Lifecycle.RestartMatches != "after_spend_evict" {
		t.Fatalf("unexpected recorded lifecycle: %+v", corpus.Compiled.Lifecycle)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	service = newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-listings")
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.AfterSpendEvict)
	db.Close()
}

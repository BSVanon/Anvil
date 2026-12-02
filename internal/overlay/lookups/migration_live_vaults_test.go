package lookups

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type migrationLiveVaultCorpus struct {
	Items    []json.RawMessage          `json:"items"`
	Compiled migrationLiveVaultCompiled `json:"compiled"`
}

type migrationLiveEmptyAnswers struct {
	Cases          int    `json:"cases"`
	CountEach      int    `json:"count_each"`
	AnswerEncoding string `json:"answer_encoding"`
	SHA256         string `json:"sha256"`
}

type migrationLiveVaultCompiled struct {
	Admission struct {
		Items           int `json:"items"`
		AdmittedOutputs int `json:"admitted_outputs"`
	} `json:"admission"`
	Queries   migrationLiveEmptyAnswers `json:"queries"`
	Lifecycle struct {
		RestartMatches string `json:"restart_matches"`
	} `json:"lifecycle"`
	Populated struct {
		Compatibility migrationLiveMetadata `json:"compatibility"`
		Queries       struct {
			AnswerEncoding  string                        `json:"answer_encoding"`
			Initial         []migrationLiveRecordedAnswer `json:"initial"`
			AfterSpendEvict []migrationLiveRecordedAnswer `json:"after_spend_evict"`
		} `json:"queries"`
		Lifecycle struct {
			SpentRemoved   int    `json:"spent_removed"`
			EvictedRemoved int    `json:"evicted_removed"`
			RestartMatches string `json:"restart_matches"`
		} `json:"lifecycle"`
	} `json:"populated"`
}

type migrationLiveVaultRecord struct {
	tx       *transaction.Transaction
	vout     uint32
	outpoint *transaction.Outpoint
	metadata json.RawMessage
	seconds  int64
}

func migrationLiveVaultGolden(t testing.TB) *differential.File {
	t.Helper()
	files, err := differential.Load(differentialDir)
	if err != nil {
		t.Fatal(err)
	}
	file := files["vault"]
	if file == nil || len(file.Records) < 2 {
		t.Fatalf("golden vault records=%d", len(file.Records))
	}
	return file
}

func migrationLiveVaultTransaction(record differential.Record) *transaction.Transaction {
	tx := transaction.NewTransaction()
	for _, output := range record.Outputs {
		locking := script.Script(output.Script)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
	}
	return tx
}

func migrationLiveCompiledVaultMetadata(t testing.TB, file *differential.File) []json.RawMessage {
	t.Helper()
	manager := topics.NewOrdLockBuyTopicManager()
	metadata := make([]json.RawMessage, 0, len(file.Records))
	for _, record := range file.Records {
		tx := migrationLiveVaultTransaction(record)
		instructions, err := manager.Admit(tx.Bytes(), nil)
		if err != nil || instructions == nil {
			t.Fatalf("record %s compiled admission=%+v err=%v", record.ID, instructions, err)
		}
		item, ok := instructions.OutputMetadata[int(record.Vout)]
		if !ok {
			t.Fatalf("record %s output %d not admitted", record.ID, record.Vout)
		}
		metadata = append(metadata, item)
	}
	return metadata
}

func migrationLiveVaultRecords(t testing.TB, file *differential.File, metadata []json.RawMessage) []migrationLiveVaultRecord {
	t.Helper()
	if len(metadata) != len(file.Records) {
		t.Fatalf("vault metadata=%d records=%d", len(metadata), len(file.Records))
	}
	records := make([]migrationLiveVaultRecord, 0, len(file.Records))
	for i, record := range file.Records {
		tx := migrationLiveVaultTransaction(record)
		item := metadata[i]
		records = append(records, migrationLiveVaultRecord{
			tx: tx, vout: record.Vout, outpoint: migrationLiveOutpoint(tx, record.Vout),
			metadata: item, seconds: migrationLiveAdmissionSecond(t, item),
		})
	}
	return records
}

func migrationLiveVaultQueries(records []migrationLiveVaultRecord) []migrationLiveQuery {
	return []migrationLiveQuery{
		{"all", `{}`}, {"token-live", `{"tokenId":"` + liveListedID + `"}`},
		{"first-outpoint", `{"outpoint":"` + records[0].outpoint.String() + `"}`},
		{"page", `{"limit":1,"offset":1}`},
	}
}

func migrationLiveEmptyVaultQueries() []migrationLiveQuery {
	return []migrationLiveQuery{
		{"all", `{}`}, {"token-live", `{"tokenId":"` + liveListedID + `"}`},
		{"missing-outpoint", `{"outpoint":"` + liveMissingOutpoint + `"}`}, {"page", `{"limit":1,"offset":1}`},
	}
}

func migrationLiveAssertEmpty(t testing.TB, got []migrationLiveRecordedAnswer, want migrationLiveEmptyAnswers) {
	t.Helper()
	if len(got) != want.Cases {
		t.Fatalf("empty query cases=%d, recorded %d", len(got), want.Cases)
	}
	for _, answer := range got {
		if answer.Count != want.CountEach || answer.SHA256 != want.SHA256 {
			t.Fatalf("%s count/hash=%d/%s, recorded %d/%s", answer.ID, answer.Count, answer.SHA256, want.CountEach, want.SHA256)
		}
	}
}

func migrationLiveSeedDeclaredVaults(t testing.TB, service *declaredlookup.LookupService, records []migrationLiveVaultRecord) []*transaction.Outpoint {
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

func migrationLiveSeedCompiledVaults(t testing.TB, service *OrdLockBuyLookupService, records []migrationLiveVaultRecord) []*transaction.Outpoint {
	t.Helper()
	outpoints := make([]*transaction.Outpoint, 0, len(records))
	for _, record := range records {
		if err := service.BackfillFromLegacyMetadata(record.outpoint, record.metadata); err != nil {
			t.Fatal(err)
		}
		outpoints = append(outpoints, record.outpoint)
	}
	return outpoints
}

func TestMigrationDeclaredLiveEmptyVaultAnswersMatchCompiledRecord(t *testing.T) {
	var corpus migrationLiveVaultCorpus
	loadMigrationLiveJSON(t, "ordlock_buy_vaults.json", &corpus)
	declaration := migrationLiveDeclaration(t, "tm_ordlock_buy_vaults.json")
	path := filepath.Join(t.TempDir(), "declared-empty")
	db := openMigrationLiveDB(t, path)
	service := newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-empty-vaults")
	migrationLiveAssertEmpty(t, migrationLiveObserve(t, service, declaration.Service, migrationLiveEmptyVaultQueries()), corpus.Compiled.Queries)
	if len(corpus.Items) != corpus.Compiled.Admission.Items || corpus.Compiled.Admission.AdmittedOutputs != 0 || corpus.Compiled.Lifecycle.RestartMatches != "initial" {
		t.Fatalf("unexpected empty vault record: %+v", corpus.Compiled)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	service = newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-empty-vaults")
	migrationLiveAssertEmpty(t, migrationLiveObserve(t, service, declaration.Service, migrationLiveEmptyVaultQueries()), corpus.Compiled.Queries)
	db.Close()
}

func TestCompiledMigrationLiveEmptyVaultAnswersMatchRecordedConstants_DELETE_WITH_COMPILED(t *testing.T) {
	var corpus migrationLiveVaultCorpus
	loadMigrationLiveJSON(t, "ordlock_buy_vaults.json", &corpus)
	path := filepath.Join(t.TempDir(), "compiled-empty")
	db := openMigrationLiveDB(t, path)
	service := NewOrdLockBuyLookupService(db)
	migrationLiveAssertEmpty(t, migrationLiveObserve(t, service, topics.OrdLockBuyLookupServiceName, migrationLiveEmptyVaultQueries()), corpus.Compiled.Queries)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	migrationLiveAssertEmpty(t, migrationLiveObserve(t, NewOrdLockBuyLookupService(db), topics.OrdLockBuyLookupServiceName, migrationLiveEmptyVaultQueries()), corpus.Compiled.Queries)
	db.Close()
}

func TestMigrationDeclaredPopulatedVaultLifecycleMatchesCompiledRecord(t *testing.T) {
	var corpus migrationLiveVaultCorpus
	loadMigrationLiveJSON(t, "ordlock_buy_vaults.json", &corpus)
	records := migrationLiveVaultRecords(t, migrationLiveVaultGolden(t), migrationLiveMetadataBytes(t, corpus.Compiled.Populated.Compatibility))
	path := filepath.Join(t.TempDir(), "declared")
	db := openMigrationLiveDB(t, path)
	declaration := migrationLiveDeclaration(t, "tm_ordlock_buy_vaults.json")
	service := newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-populated-vaults")
	outpoints := migrationLiveSeedDeclaredVaults(t, service, records)
	queries := migrationLiveVaultQueries(records)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Populated.Queries.Initial)
	migrationLiveSpendEvict(t, service, declaration.Manager, outpoints)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Populated.Queries.AfterSpendEvict)
	lifecycle := corpus.Compiled.Populated.Lifecycle
	if lifecycle.SpentRemoved != 1 || lifecycle.EvictedRemoved != 1 || lifecycle.RestartMatches != "after_spend_evict" {
		t.Fatalf("unexpected populated lifecycle: %+v", lifecycle)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	service = newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-populated-vaults")
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Populated.Queries.AfterSpendEvict)
	db.Close()
}

func TestCompiledMigrationPopulatedVaultLifecycleMatchesRecordedConstants_DELETE_WITH_COMPILED(t *testing.T) {
	var corpus migrationLiveVaultCorpus
	loadMigrationLiveJSON(t, "ordlock_buy_vaults.json", &corpus)
	records := migrationLiveVaultRecords(t, migrationLiveVaultGolden(t), migrationLiveMetadataBytes(t, corpus.Compiled.Populated.Compatibility))
	path := filepath.Join(t.TempDir(), "compiled")
	db := openMigrationLiveDB(t, path)
	service := NewOrdLockBuyLookupService(db)
	outpoints := migrationLiveSeedCompiledVaults(t, service, records)
	queries := migrationLiveVaultQueries(records)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, topics.OrdLockBuyLookupServiceName, queries), corpus.Compiled.Populated.Queries.Initial)
	migrationLiveSpendEvict(t, service, topics.OrdLockBuyTopicName, outpoints)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, service, topics.OrdLockBuyLookupServiceName, queries), corpus.Compiled.Populated.Queries.AfterSpendEvict)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	migrationLiveAssertAnswers(t, migrationLiveObserve(t, NewOrdLockBuyLookupService(db), topics.OrdLockBuyLookupServiceName, queries), corpus.Compiled.Populated.Queries.AfterSpendEvict)
	db.Close()
}

func TestCompiledMigrationGoldenVaultRuntimeMetadataMatchesDeclared_DELETE_WITH_COMPILED(t *testing.T) {
	file := migrationLiveVaultGolden(t)
	records := migrationLiveVaultRecords(t, file, migrationLiveCompiledVaultMetadata(t, file))
	declaration := migrationLiveDeclaration(t, "tm_ordlock_buy_vaults.json")
	service := newMigrationLiveDeclaredNamespace(t, declaration, newLookupDB(t), "migration-vault-runtime")
	migrationLiveSeedDeclaredVaults(t, service, records)
}

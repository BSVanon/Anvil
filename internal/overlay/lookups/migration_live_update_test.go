package lookups

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var updateMigrationLive = flag.Bool("update-live", false, "rewrite live compiled answers from compiled managers and lookups")

func TestUpdateMigrationLiveAnswersFromCompiledCode(t *testing.T) {
	if !*updateMigrationLive {
		t.Skip("pass -update-live to rewrite compiled live answers")
	}
	var listings migrationLiveListingCorpus
	loadMigrationLiveJSON(t, "ordlock_listings.json", &listings)
	listingCompiled := buildMigrationLiveListingCompiled(t, listings)
	writeMigrationLiveCompiled(t, "ordlock_listings.json", listingCompiled)

	var offers migrationLiveOfferCorpus
	loadMigrationLiveJSON(t, "dex_swap.json", &offers)
	offerCompiled := buildMigrationLiveOfferCompiled(t, offers)
	writeMigrationLiveCompiled(t, "dex_swap.json", offerCompiled)

	var vaults migrationLiveVaultCorpus
	loadMigrationLiveJSON(t, "ordlock_buy_vaults.json", &vaults)
	vaultCompiled := buildMigrationLiveVaultCompiled(t, vaults)
	writeMigrationLiveCompiled(t, "ordlock_buy_vaults.json", vaultCompiled)

	writeMigrationSparseCompiled(t)
}

func buildMigrationLiveListingCompiled(t *testing.T, corpus migrationLiveListingCorpus) migrationLiveListingCompiled {
	metadata := migrationLiveCompiledListingMetadata(t, corpus)
	records := migrationLiveCompiledListingRecords(t, corpus, metadata)
	var compiled migrationLiveListingCompiled
	compiled.Admission.Transactions = len(corpus.Items)
	compiled.Admission.AdmittedOutputs = len(metadata)
	compiled.Compatibility = migrationLiveRecordedMetadata(metadata)
	compiled.Queries.AnswerEncoding = "sha256(JSON ordered outpoint strings)"
	compiled.Lifecycle.SpentRemoved = 1
	compiled.Lifecycle.EvictedRemoved = 1
	compiled.Lifecycle.RestartMatches = "after_spend_evict"
	path := filepath.Join(t.TempDir(), "listing-update")
	db := openMigrationLiveDB(t, path)
	service := NewOrdLockLookupService(db)
	outpoints := migrationLiveSeedCompiledListings(t, service, records)
	queries := migrationLiveListingQueries()
	compiled.Queries.Initial = migrationLiveObserve(t, service, topics.OrdLockLookupServiceName, queries)
	migrationLiveSpendEvict(t, service, topics.OrdLockTopicName, outpoints)
	compiled.Queries.AfterSpendEvict = migrationLiveObserve(t, service, topics.OrdLockLookupServiceName, queries)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	restarted := migrationLiveObserve(t, NewOrdLockLookupService(db), topics.OrdLockLookupServiceName, queries)
	migrationLiveAssertAnswers(t, restarted, compiled.Queries.AfterSpendEvict)
	db.Close()
	return compiled
}

func migrationLiveUniform(t testing.TB, answers []migrationLiveRecordedAnswer) migrationLiveUniformAnswers {
	t.Helper()
	if len(answers) == 0 {
		t.Fatal("no query answers")
	}
	first := answers[0]
	for _, answer := range answers[1:] {
		if answer.Count != first.Count || answer.SHA256 != first.SHA256 {
			t.Fatalf("answers are not uniform: %+v", answers)
		}
	}
	return migrationLiveUniformAnswers{Cases: len(answers), CountEach: first.Count, SHA256: first.SHA256}
}

func buildMigrationLiveOfferCompiled(t *testing.T, corpus migrationLiveOfferCorpus) migrationLiveOfferCompiled {
	record := migrationLiveOfferRecordFromCompiled(t, corpus)
	var compiled migrationLiveOfferCompiled
	compiled.Admission.Items = len(corpus.Items)
	compiled.Admission.AdmittedOutputs = 1
	compiled.Filters = migrationLiveOfferFiltersFromMetadata(t, record.metadata)
	queries := migrationLiveOfferQueries(compiled.Filters)
	compiled.Queries.AnswerEncoding = "sha256(JSON ordered outpoint strings)"
	compiled.Lifecycle.SpentRemoved = 1
	compiled.Lifecycle.RestartMatches = "after_spend"
	path := filepath.Join(t.TempDir(), "offer-update")
	db := openMigrationLiveDB(t, path)
	service := NewDEXSwapLookupService(db)
	if err := service.BackfillFromLegacyMetadata(record.outpoint, record.metadata); err != nil {
		t.Fatal(err)
	}
	compiled.Queries.Initial = migrationLiveUniform(t, migrationLiveObserve(t, service, topics.DEXSwapLookupServiceName, queries))
	migrationLiveSpendEvict(t, service, topics.DEXSwapTopicName, []*transaction.Outpoint{record.outpoint})
	compiled.Queries.AfterSpend = migrationLiveUniform(t, migrationLiveObserve(t, service, topics.DEXSwapLookupServiceName, queries))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	restarted := migrationLiveObserve(t, NewDEXSwapLookupService(db), topics.DEXSwapLookupServiceName, queries)
	migrationLiveAssertUniform(t, restarted, compiled.Queries.AfterSpend)
	db.Close()
	return compiled
}

func migrationLiveEmpty(t testing.TB, answers []migrationLiveRecordedAnswer) migrationLiveEmptyAnswers {
	t.Helper()
	uniform := migrationLiveUniform(t, answers)
	return migrationLiveEmptyAnswers{Cases: uniform.Cases, CountEach: uniform.CountEach, AnswerEncoding: "sha256(JSON ordered outpoint strings)", SHA256: uniform.SHA256}
}

func buildMigrationLiveVaultCompiled(t *testing.T, corpus migrationLiveVaultCorpus) migrationLiveVaultCompiled {
	var compiled migrationLiveVaultCompiled
	compiled.Admission.Items = len(corpus.Items)
	compiled.Queries = migrationLiveEmpty(t, migrationLiveObserve(t, NewOrdLockBuyLookupService(newLookupDB(t)), topics.OrdLockBuyLookupServiceName, migrationLiveEmptyVaultQueries()))
	compiled.Lifecycle.RestartMatches = "initial"
	file := migrationLiveVaultGolden(t)
	metadata := migrationLiveCompiledVaultMetadata(t, file)
	records := migrationLiveVaultRecords(t, file, metadata)
	compiled.Populated.Compatibility = migrationLiveRecordedMetadata(metadata)
	compiled.Populated.Queries.AnswerEncoding = "sha256(JSON ordered outpoint strings)"
	compiled.Populated.Lifecycle.SpentRemoved = 1
	compiled.Populated.Lifecycle.EvictedRemoved = 1
	compiled.Populated.Lifecycle.RestartMatches = "after_spend_evict"
	path := filepath.Join(t.TempDir(), "vault-update")
	db := openMigrationLiveDB(t, path)
	service := NewOrdLockBuyLookupService(db)
	outpoints := migrationLiveSeedCompiledVaults(t, service, records)
	queries := migrationLiveVaultQueries(records)
	compiled.Populated.Queries.Initial = migrationLiveObserve(t, service, topics.OrdLockBuyLookupServiceName, queries)
	migrationLiveSpendEvict(t, service, topics.OrdLockBuyTopicName, outpoints)
	compiled.Populated.Queries.AfterSpendEvict = migrationLiveObserve(t, service, topics.OrdLockBuyLookupServiceName, queries)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	restarted := migrationLiveObserve(t, NewOrdLockBuyLookupService(db), topics.OrdLockBuyLookupServiceName, queries)
	migrationLiveAssertAnswers(t, restarted, compiled.Populated.Queries.AfterSpendEvict)
	db.Close()
	return compiled
}

func writeMigrationLiveCompiled(t testing.TB, name string, compiled any) {
	t.Helper()
	path := filepath.Join("..", "declared", "testdata", "live", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Fetched  string          `json:"fetched"`
		Source   string          `json:"source"`
		Items    json.RawMessage `json:"items"`
		Compiled json.RawMessage `json:"compiled"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	document.Compiled, err = json.Marshal(compiled)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := json.MarshalIndent(document, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	updated = append(updated, '\n')
	if err := os.WriteFile(path, updated, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeMigrationSparseCompiled(t *testing.T) {
	var recorded migrationSparseRecorded
	loadMigrationLiveJSON(t, "sparse_token_selectors.json", &recorded)
	files, err := differential.Load(differentialDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"listing", "vault"} {
		pair := queryPairs()[name]
		matching, nonmatching, token := migrationSparseMetadata(t, pair, files[name])
		db, _ := migrationSparseCompiledStore(t, pair, matching, nonmatching, recorded.Records, recorded.MatchingRecords)
		answer, _ := migrationSparseCompiledAnswer(t, pair, db, token)
		answer.ID = "token"
		if name == "listing" {
			recorded.Compiled.Listing = answer
		} else {
			recorded.Compiled.Vault = answer
		}
	}
	path := filepath.Join("..", "declared", "testdata", "live", "sparse_token_selectors.json")
	data, err := json.MarshalIndent(recorded, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

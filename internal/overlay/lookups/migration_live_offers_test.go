package lookups

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type migrationLiveOfferCorpus struct {
	Items []struct {
		BEEF        string `json:"beef"`
		OutputIndex uint32 `json:"output_index"`
	} `json:"items"`
	Compiled migrationLiveOfferCompiled `json:"compiled"`
}

type migrationLiveUniformAnswers struct {
	Cases     int    `json:"cases"`
	CountEach int    `json:"count_each"`
	SHA256    string `json:"sha256"`
}

type migrationLiveOfferCompiled struct {
	Admission struct {
		Items           int `json:"items"`
		AdmittedOutputs int `json:"admitted_outputs"`
	} `json:"admission"`
	Filters migrationLiveOfferFilters `json:"filters"`
	Queries struct {
		AnswerEncoding string                      `json:"answer_encoding"`
		Initial        migrationLiveUniformAnswers `json:"initial"`
		AfterSpend     migrationLiveUniformAnswers `json:"after_spend"`
	} `json:"queries"`
	Lifecycle struct {
		SpentRemoved   int    `json:"spent_removed"`
		RestartMatches string `json:"restart_matches"`
	} `json:"lifecycle"`
}

type migrationLiveOfferFilters struct {
	Maker               string `json:"maker"`
	OfferingTokenTxid   string `json:"offering_txid,omitempty"`
	RequestingTokenTxid string `json:"requesting_txid,omitempty"`
}

type migrationLiveOfferRecord struct {
	tx       *transaction.Transaction
	vout     uint32
	outpoint *transaction.Outpoint
	metadata json.RawMessage
}

func migrationLiveOfferRecordFromCompiled(t testing.TB, corpus migrationLiveOfferCorpus) migrationLiveOfferRecord {
	t.Helper()
	record := migrationLiveOfferRecordFromCorpus(t, corpus)
	instructions, err := topics.NewDEXSwapTopicManager().Admit(record.tx.Bytes(), nil)
	if err != nil || instructions == nil || len(instructions.OutputsToAdmit) != 1 || uint32(instructions.OutputsToAdmit[0]) != record.vout {
		t.Fatalf("compiled admission=%+v err=%v", instructions, err)
	}
	record.metadata = instructions.OutputMetadata[int(record.vout)]
	return record
}

func migrationLiveOfferRecordFromCorpus(t testing.TB, corpus migrationLiveOfferCorpus) migrationLiveOfferRecord {
	t.Helper()
	if len(corpus.Items) != 1 {
		t.Fatalf("offers=%d", len(corpus.Items))
	}
	blob, err := base64.StdEncoding.DecodeString(corpus.Items[0].BEEF)
	if err != nil {
		t.Fatal(err)
	}
	beef, txid, err := transaction.NewBeefFromAtomicBytes(blob)
	if err != nil {
		t.Fatal(err)
	}
	tx := beef.FindTransactionByHash(txid)
	if tx == nil {
		t.Fatal("atomic BEEF has no focus transaction")
	}
	vout := corpus.Items[0].OutputIndex
	return migrationLiveOfferRecord{tx: tx, vout: vout, outpoint: migrationLiveOutpoint(tx, vout)}
}

func migrationLiveOfferFiltersFromMetadata(t testing.TB, metadata json.RawMessage) migrationLiveOfferFilters {
	t.Helper()
	var entry struct {
		Maker    string `json:"maker"`
		Offering struct {
			Token *struct {
				Txid string `json:"txid"`
			} `json:"token"`
		} `json:"offering"`
		Requesting struct {
			Token *struct {
				Txid string `json:"txid"`
			} `json:"token"`
		} `json:"requesting"`
	}
	if err := json.Unmarshal(metadata, &entry); err != nil {
		t.Fatal(err)
	}
	filters := migrationLiveOfferFilters{Maker: entry.Maker}
	if entry.Offering.Token != nil {
		filters.OfferingTokenTxid = entry.Offering.Token.Txid
	}
	if entry.Requesting.Token != nil {
		filters.RequestingTokenTxid = entry.Requesting.Token.Txid
	}
	return filters
}

func migrationLiveOfferQueries(filters migrationLiveOfferFilters) []migrationLiveQuery {
	queries := []migrationLiveQuery{{"all", `{"list":"all"}`}, {"empty", `{}`}, {"maker", migrationLiveFilter("maker", filters.Maker)}}
	if filters.OfferingTokenTxid != "" {
		value := filters.OfferingTokenTxid
		queries = append(queries, migrationLiveQuery{"offering-lower", migrationLiveFilter("offering_token_txid", value)}, migrationLiveQuery{"offering-upper", migrationLiveFilter("offering_token_txid", strings.ToUpper(value))})
	}
	if filters.RequestingTokenTxid != "" {
		value := filters.RequestingTokenTxid
		queries = append(queries, migrationLiveQuery{"requesting-lower", migrationLiveFilter("requesting_token_txid", value)}, migrationLiveQuery{"requesting-upper", migrationLiveFilter("requesting_token_txid", strings.ToUpper(value))})
	}
	return queries
}

func migrationLiveAssertUniform(t testing.TB, got []migrationLiveRecordedAnswer, want migrationLiveUniformAnswers) {
	t.Helper()
	if len(got) != want.Cases {
		t.Fatalf("query cases=%d, recorded %d", len(got), want.Cases)
	}
	for _, answer := range got {
		if answer.Count != want.CountEach || answer.SHA256 != want.SHA256 {
			t.Fatalf("%s count/hash=%d/%s, recorded %d/%s", answer.ID, answer.Count, answer.SHA256, want.CountEach, want.SHA256)
		}
	}
}

func migrationLiveSeedDeclaredOffer(t testing.TB, service *declaredlookup.LookupService, record migrationLiveOfferRecord) {
	t.Helper()
	seconds := int64(1)
	if err := service.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: []declaredlookup.ReindexItem{{Transaction: record.tx, Vout: record.vout, AdmissionTime: &seconds}}}); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationDeclaredLiveOfferAnswersMatchCompiledRecord(t *testing.T) {
	var corpus migrationLiveOfferCorpus
	loadMigrationLiveJSON(t, "dex_swap.json", &corpus)
	record := migrationLiveOfferRecordFromCorpus(t, corpus)
	if len(corpus.Items) != corpus.Compiled.Admission.Items || corpus.Compiled.Admission.AdmittedOutputs != 1 {
		t.Fatalf("admission record=%+v items=%d", corpus.Compiled.Admission, len(corpus.Items))
	}
	path := filepath.Join(t.TempDir(), "declared")
	db := openMigrationLiveDB(t, path)
	declaration := migrationLiveDeclaration(t, "tm_dex_swap.json")
	service := newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-offers")
	migrationLiveSeedDeclaredOffer(t, service, record)
	queries := migrationLiveOfferQueries(corpus.Compiled.Filters)
	migrationLiveAssertUniform(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.Initial)
	migrationLiveSpendEvict(t, service, declaration.Manager, []*transaction.Outpoint{record.outpoint})
	migrationLiveAssertUniform(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.AfterSpend)
	if corpus.Compiled.Lifecycle.SpentRemoved != 1 || corpus.Compiled.Lifecycle.RestartMatches != "after_spend" {
		t.Fatalf("unexpected recorded lifecycle: %+v", corpus.Compiled.Lifecycle)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	service = newMigrationLiveDeclaredNamespace(t, declaration, db, "migration-live-offers")
	migrationLiveAssertUniform(t, migrationLiveObserve(t, service, declaration.Service, queries), corpus.Compiled.Queries.AfterSpend)
	db.Close()
}

func TestCompiledMigrationLiveOfferAnswersMatchRecordedConstants_DELETE_WITH_COMPILED(t *testing.T) {
	var corpus migrationLiveOfferCorpus
	loadMigrationLiveJSON(t, "dex_swap.json", &corpus)
	record := migrationLiveOfferRecordFromCompiled(t, corpus)
	path := filepath.Join(t.TempDir(), "compiled")
	db := openMigrationLiveDB(t, path)
	service := NewDEXSwapLookupService(db)
	if err := service.BackfillFromLegacyMetadata(record.outpoint, record.metadata); err != nil {
		t.Fatal(err)
	}
	filters := migrationLiveOfferFiltersFromMetadata(t, record.metadata)
	if filters != corpus.Compiled.Filters {
		t.Fatalf("compiled filters=%+v recorded=%+v", filters, corpus.Compiled.Filters)
	}
	queries := migrationLiveOfferQueries(corpus.Compiled.Filters)
	migrationLiveAssertUniform(t, migrationLiveObserve(t, service, topics.DEXSwapLookupServiceName, queries), corpus.Compiled.Queries.Initial)
	migrationLiveSpendEvict(t, service, topics.DEXSwapTopicName, []*transaction.Outpoint{record.outpoint})
	migrationLiveAssertUniform(t, migrationLiveObserve(t, service, topics.DEXSwapLookupServiceName, queries), corpus.Compiled.Queries.AfterSpend)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openMigrationLiveDB(t, path)
	migrationLiveAssertUniform(t, migrationLiveObserve(t, NewDEXSwapLookupService(db), topics.DEXSwapLookupServiceName, queries), corpus.Compiled.Queries.AfterSpend)
	db.Close()
}

package lookups

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// liveListedID is the token id of the live corpus listings: a public mainnet
// outpoint, kept out of query literals so secret scanners do not misread it.
const liveListedID = "429bf19906897c0444a53bdf236473b1b3965a95a03f20863de640f49241d929_0"

type migrationLiveListingCorpus struct {
	Items []struct {
		Txid     string `json:"txid"`
		RawTxHex string `json:"raw_tx_hex"`
	} `json:"items"`
}

type migrationLiveOfferCorpus struct {
	Items []struct {
		BEEF        string `json:"beef"`
		OutputIndex uint32 `json:"output_index"`
	} `json:"items"`
}

func TestMigrationLiveCorpusQueriesLifecycleAndRestart(t *testing.T) {
	t.Run("listings", testMigrationLiveListings)
	t.Run("offers", testMigrationLiveOffers)
	t.Run("empty-vaults", testMigrationLiveEmptyVaults)
}

func testMigrationLiveListings(t *testing.T) {
	var corpus migrationLiveListingCorpus
	loadMigrationLiveJSON(t, "ordlock_listings.json", &corpus)
	declaration := migrationLiveDeclaration(t, "tm_ordlock_listings.json")
	manager := admission.NewTopicManager(declaration)
	compiledPath, declaredPath := filepath.Join(t.TempDir(), "compiled"), filepath.Join(t.TempDir(), "declared")
	compiledDB := openMigrationLiveDB(t, compiledPath)
	declaredDB := openMigrationLiveDB(t, declaredPath)
	compiled := NewOrdLockLookupService(compiledDB)
	declaredService := newMigrationLiveDeclared(t, declaration, manager, declaredDB)
	items := make([]declaredlookup.ReindexItem, 0, 95)
	var outpoints []*transaction.Outpoint
	var compatibility []json.RawMessage
	base := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	for i, item := range corpus.Items {
		raw := migrationLiveHex(t, item.RawTxHex)
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		instructions, err := topics.NewOrdLockTopicManager().Admit(raw, nil)
		if err != nil {
			t.Fatalf("%s admission: %v", item.Txid, err)
		}
		if instructions == nil {
			continue
		}
		stamp := base.Add(time.Duration(i) * time.Second)
		stampText := stamp.Format(time.RFC3339)
		seconds := stamp.Unix()
		for _, vout := range instructions.OutputsToAdmit {
			op := &transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(vout)}
			metadata := migrationLiveListingMetadata(t, instructions.OutputMetadata[vout], op, stampText)
			if err := compiled.BackfillFromLegacyMetadata(op, metadata); err != nil {
				t.Fatal(err)
			}
			items = append(items, declaredlookup.ReindexItem{Transaction: tx, Vout: uint32(vout), AdmissionTime: &seconds})
			outpoints = append(outpoints, op)
			compatibility = append(compatibility, metadata)
		}
	}
	if err := declaredService.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: items}); err != nil {
		t.Fatal(err)
	}
	for i, outpoint := range outpoints {
		assertMigrationLiveCompatibility(t, declaredService, outpoint, compatibility[i])
	}
	queries := []string{
		`{}`, `{"limit":500}`, `{"limit":5}`, `{"limit":5,"offset":5}`, `{"limit":5,"offset":10000}`,
		`{"tokenId":"` + liveListedID + `"}`,
		`{"tokenId":"` + strings.ToUpper(liveListedID) + `"}`,
		`{"tokenId":"` + liveListedID + `","limit":2,"offset":1}`,
		`{"tick":"blaster"}`, `{"cancelAddress":"1JpvAzE1Ymw5SWmA9rEJjgnic2VH3u8YXb"}`,
		`{"cancelAddress":"1Q42s7YRyoAfvY3hh3FAdFwp5KkbN4vt65"}`,
		`{"cancelAddress":"1JpvAzE1Ymw5SWmA9rEJjgnic2VH3u8YXb","tokenId":"` + liveListedID + `"}`,
	}
	compareMigrationLiveQueries(t, compiled, declaredService, declaration.Service, queries)
	spendEvictMigrationLive(t, compiled, declaredService, declaration.Manager, outpoints)
	compareMigrationLiveQueries(t, compiled, declaredService, declaration.Service, queries)
	if err := compiledDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := declaredDB.Close(); err != nil {
		t.Fatal(err)
	}
	compiledDB = openMigrationLiveDB(t, compiledPath)
	declaredDB = openMigrationLiveDB(t, declaredPath)
	compareMigrationLiveQueries(t, NewOrdLockLookupService(compiledDB), newMigrationLiveDeclared(t, declaration, manager, declaredDB), declaration.Service, queries)
	compiledDB.Close()
	declaredDB.Close()
}

func testMigrationLiveOffers(t *testing.T) {
	var corpus migrationLiveOfferCorpus
	loadMigrationLiveJSON(t, "dex_swap.json", &corpus)
	if len(corpus.Items) != 1 {
		t.Fatalf("offers=%d", len(corpus.Items))
	}
	declaration := migrationLiveDeclaration(t, "tm_dex_swap.json")
	manager := admission.NewTopicManager(declaration)
	compiledPath, declaredPath := filepath.Join(t.TempDir(), "compiled"), filepath.Join(t.TempDir(), "declared")
	compiledDB, declaredDB := openMigrationLiveDB(t, compiledPath), openMigrationLiveDB(t, declaredPath)
	compiled := NewDEXSwapLookupService(compiledDB)
	declaredService := newMigrationLiveDeclared(t, declaration, manager, declaredDB)
	blob, err := base64.StdEncoding.DecodeString(corpus.Items[0].BEEF)
	if err != nil {
		t.Fatal(err)
	}
	beef, txid, err := transaction.NewBeefFromAtomicBytes(blob)
	if err != nil {
		t.Fatal(err)
	}
	tx := beef.FindTransactionByHash(txid)
	instructions, err := topics.NewDEXSwapTopicManager().Admit(tx.Bytes(), nil)
	if err != nil || instructions == nil || len(instructions.OutputsToAdmit) != 1 {
		t.Fatalf("admission=%+v err=%v", instructions, err)
	}
	vout := uint32(instructions.OutputsToAdmit[0])
	op := &transaction.Outpoint{Txid: *txid, Index: vout}
	metadata := instructions.OutputMetadata[int(vout)]
	if err := compiled.BackfillFromLegacyMetadata(op, metadata); err != nil {
		t.Fatal(err)
	}
	seconds := int64(1)
	if err := declaredService.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: []declaredlookup.ReindexItem{{Transaction: tx, Vout: vout, AdmissionTime: &seconds}}}); err != nil {
		t.Fatal(err)
	}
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
	queries := []string{`{"list":"all"}`, `{}`, migrationLiveFilter("maker", entry.Maker)}
	if entry.Offering.Token != nil {
		queries = append(queries, migrationLiveFilter("offering_token_txid", entry.Offering.Token.Txid), migrationLiveFilter("offering_token_txid", strings.ToUpper(entry.Offering.Token.Txid)))
	}
	if entry.Requesting.Token != nil {
		queries = append(queries, migrationLiveFilter("requesting_token_txid", entry.Requesting.Token.Txid), migrationLiveFilter("requesting_token_txid", strings.ToUpper(entry.Requesting.Token.Txid)))
	}
	compareMigrationLiveQueries(t, compiled, declaredService, declaration.Service, queries)
	spendEvictMigrationLive(t, compiled, declaredService, declaration.Manager, []*transaction.Outpoint{op})
	compareMigrationLiveQueries(t, compiled, declaredService, declaration.Service, queries)
	compiledDB.Close()
	declaredDB.Close()
	compiledDB, declaredDB = openMigrationLiveDB(t, compiledPath), openMigrationLiveDB(t, declaredPath)
	compareMigrationLiveQueries(t, NewDEXSwapLookupService(compiledDB), newMigrationLiveDeclared(t, declaration, manager, declaredDB), declaration.Service, queries)
	compiledDB.Close()
	declaredDB.Close()
}

func testMigrationLiveEmptyVaults(t *testing.T) {
	declaration := migrationLiveDeclaration(t, "tm_ordlock_buy_vaults.json")
	compiledDB, declaredDB := newLookupDB(t), newLookupDB(t)
	declaredService := newMigrationLiveDeclared(t, declaration, admission.NewTopicManager(declaration), declaredDB)
	queries := []string{`{}`, `{"tokenId":"` + liveListedID + `"}`, `{"outpoint":"abababababababababababababababababababababababababababababababab_0"}`, `{"limit":1,"offset":1}`}
	compareMigrationLiveQueries(t, NewOrdLockBuyLookupService(compiledDB), declaredService, declaration.Service, queries)
}

func migrationLiveDeclaration(t testing.TB, name string) *declared.Declaration {
	t.Helper()
	data, err := migration.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return declaration
}

func newMigrationLiveDeclared(t testing.TB, declaration *declared.Declaration, manager *admission.TopicManager, db *leveldb.DB) *declaredlookup.LookupService {
	t.Helper()
	service, err := declaredlookup.New(declaration, db, manager, declaredlookup.Options{Namespace: "migration-live"})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func migrationLiveListingMetadata(t testing.TB, metadata json.RawMessage, outpoint *transaction.Outpoint, admittedAt string) json.RawMessage {
	t.Helper()
	var entry topics.OrdLockEntry
	if err := json.Unmarshal(metadata, &entry); err != nil {
		t.Fatal(err)
	}
	entry.Outpoint = outpoint.Txid.String() + "_" + migrationLiveUint(outpoint.Index)
	entry.AdmittedAt = admittedAt
	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func assertMigrationLiveCompatibility(t testing.TB, service *declaredlookup.LookupService, outpoint *transaction.Outpoint, want json.RawMessage) {
	t.Helper()
	got, present, err := service.CompatibilityMetadata(outpoint)
	if err != nil || !present {
		t.Fatalf("compatibility metadata present=%v err=%v", present, err)
	}
	if bytes.Contains(want, []byte(`"outpoint":""`)) || bytes.Contains(want, []byte(`"admittedAt":""`)) {
		t.Fatalf("compiled compatibility metadata has empty runtime fields: %s", want)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("declared compatibility metadata=%s compiled=%s", got, want)
	}
}

func compareMigrationLiveQueries(t testing.TB, compiled, declaredService engine.LookupService, service string, queries []string) {
	t.Helper()
	for _, query := range queries {
		question := &lookup.LookupQuestion{Service: service, Query: json.RawMessage(query)}
		want, err := compiled.Lookup(context.Background(), question)
		if err != nil {
			t.Fatalf("compiled %s: %v", query, err)
		}
		got, err := declaredService.Lookup(context.Background(), question)
		if err != nil {
			t.Fatalf("declared %s: %v", query, err)
		}
		if !slices.Equal(migrationLiveAnswer(got), migrationLiveAnswer(want)) {
			t.Fatalf("query %s declared=%v compiled=%v", query, migrationLiveAnswer(got), migrationLiveAnswer(want))
		}
	}
}

func migrationLiveAnswer(answer *lookup.LookupAnswer) []string {
	result := make([]string, 0, len(answer.Formulas))
	for _, formula := range answer.Formulas {
		result = append(result, formula.Outpoint.Txid.String()+":"+migrationLiveUint(formula.Outpoint.Index))
	}
	return result
}

func spendEvictMigrationLive(t testing.TB, compiled, declaredService engine.LookupService, topic string, outpoints []*transaction.Outpoint) {
	t.Helper()
	if len(outpoints) == 0 {
		return
	}
	for _, service := range []engine.LookupService{compiled, declaredService} {
		if err := service.OutputSpent(context.Background(), &engine.OutputSpent{Topic: topic, Outpoint: outpoints[0]}); err != nil {
			t.Fatal(err)
		}
		if len(outpoints) > 1 {
			if err := service.OutputEvicted(context.Background(), outpoints[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func loadMigrationLiveJSON(t testing.TB, name string, target any) {
	t.Helper()
	data, err := migrationLiveData(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

func migrationLiveData(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("..", "declared", "testdata", "live", name))
}

func migrationLiveHex(t testing.TB, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func openMigrationLiveDB(t testing.TB, path string) *leveldb.DB {
	t.Helper()
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func migrationLiveFilter(name, value string) string {
	encoded, _ := json.Marshal(map[string]string{name: value})
	return string(encoded)
}

func migrationLiveUint(value uint32) string { return strconv.FormatUint(uint64(value), 10) }

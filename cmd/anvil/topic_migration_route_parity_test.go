package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	migrationdata "github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type migrationRouteFixture struct {
	declaration   *declared.Declaration
	recordIDs     map[string]string
	compatibility map[string]json.RawMessage
	cases         []differential.Case
	offerOracle   *migrationOfferOracle
}

type migrationOfferOracle struct {
	maker  string
	count  int
	digest string
}

type migrationLiveOffer struct {
	Items []struct {
		BEEF        string `json:"beef"`
		OutputIndex uint32 `json:"output_index"`
	} `json:"items"`
	Compiled struct {
		Filters struct {
			Maker string `json:"maker"`
		} `json:"filters"`
		Queries struct {
			Initial struct {
				Count  int    `json:"count_each"`
				Digest string `json:"sha256"`
			} `json:"initial"`
		} `json:"queries"`
	} `json:"compiled"`
}

func seedPreMigrationRouteFixtures(t testing.TB, dataDir string) map[string]*migrationRouteFixture {
	t.Helper()
	vectors, err := differential.Load(filepath.Join("..", "..", "internal", "overlay", "declared", "testdata", "differential"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := anviloverlay.NewDirectory(filepath.Join(dataDir, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	store := anvilstorage.New(directory.DB())
	fixtures := map[string]*migrationRouteFixture{
		"offer":   newMigrationRouteFixture(t, "tm_dex_swap.json"),
		"listing": newMigrationRouteFixture(t, "tm_ordlock_listings.json"),
		"vault":   newMigrationRouteFixture(t, "tm_ordlock_buy_vaults.json"),
	}
	seedMigrationOffer(t, store, fixtures["offer"], vectors["offer"])
	seedMigrationRecords(t, store, fixtures["listing"], vectors["listing"], []string{"L1", "L2", "L3"}, "L7")
	seedMigrationRecords(t, store, fixtures["vault"], vectors["vault"], []string{"B1", "B2", "B3", "B4"}, "")
	fixtures["listing"].cases = []differential.Case{
		migrationCase(t, vectors["listing"], "a-limit-null"),
		migrationCase(t, vectors["listing"], "a-folded-tokenid-key"),
	}
	fixtures["vault"].cases = []differential.Case{
		migrationCase(t, vectors["vault"], "cancel-empty"),
		migrationCase(t, vectors["vault"], "tokenid"),
	}
	if err := directory.Close(); err != nil {
		t.Fatal(err)
	}
	return fixtures
}

func newMigrationRouteFixture(t testing.TB, name string) *migrationRouteFixture {
	t.Helper()
	data, err := migrationdata.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return &migrationRouteFixture{
		declaration: declaration, recordIDs: make(map[string]string), compatibility: make(map[string]json.RawMessage),
	}
}

func seedMigrationOffer(t testing.TB, store *anvilstorage.Storage, fixture *migrationRouteFixture, file *differential.File) {
	t.Helper()
	var corpus migrationLiveOffer
	loadMigrationRouteJSON(t, filepath.Join("live", "dex_swap.json"), &corpus)
	if len(corpus.Items) != 1 {
		t.Fatalf("recorded offers=%d", len(corpus.Items))
	}
	blob, err := base64.StdEncoding.DecodeString(corpus.Items[0].BEEF)
	if err != nil {
		t.Fatal(err)
	}
	beef, txid, err := transaction.NewBeefFromAtomicBytes(blob)
	if err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return time.Unix(1, 0) })
	if err := store.InsertOutputs(context.Background(), fixture.declaration.Manager, txid, []uint32{corpus.Items[0].OutputIndex}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	fixture.offerOracle = &migrationOfferOracle{
		maker: corpus.Compiled.Filters.Maker, count: corpus.Compiled.Queries.Initial.Count, digest: corpus.Compiled.Queries.Initial.Digest,
	}
	seedMigrationRecords(t, store, fixture, file, nil, "R10")
}

func seedMigrationRecords(t testing.TB, store *anvilstorage.Storage, fixture *migrationRouteFixture, file *differential.File, active []string, spent string) {
	t.Helper()
	records := file.RecordByID()
	ids := append(slices.Clone(active), spent)
	for _, id := range ids {
		if id == "" {
			continue
		}
		record, ok := records[id]
		if !ok {
			t.Fatalf("record %s is absent", id)
		}
		tx := migrationRouteTransaction(record.Outputs)
		beef, err := transaction.NewBeefFromTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		stamp := migrationRecordTime(t, record)
		store.SetClock(func() time.Time { return stamp })
		if err := store.InsertOutputs(context.Background(), fixture.declaration.Manager, tx.TxID(), []uint32{record.Vout}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
		outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: record.Vout}
		if id == spent {
			spendingTxid := &chainhash.Hash{1}
			if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{outpoint}, fixture.declaration.Manager, spendingTxid); err != nil {
				t.Fatal(err)
			}
			continue
		}
		fixture.recordIDs[migrationOutpointText(outpoint.Txid.String(), outpoint.Index)] = id
		if metadata := recordedCompatibility(t, file, record, stamp); metadata != nil {
			fixture.compatibility[id] = metadata
		}
	}
}

func migrationRouteTransaction(outputs []differential.Output) *transaction.Transaction {
	tx := transaction.NewTransaction()
	for _, output := range outputs {
		locking := script.Script(bytes.Clone(output.Script))
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
	}
	return tx
}

func migrationRecordTime(t testing.TB, record differential.Record) time.Time {
	t.Helper()
	if record.AdmittedAt == "" {
		return time.Unix(1, 0).UTC()
	}
	stamp, err := time.Parse(time.RFC3339, record.AdmittedAt)
	if err != nil {
		t.Fatal(err)
	}
	return stamp
}

func recordedCompatibility(t testing.TB, file *differential.File, record differential.Record, stamp time.Time) json.RawMessage {
	t.Helper()
	for _, test := range file.Cases {
		if test.Kind != differential.KindCompat || test.Script == nil || !bytes.Equal(*test.Script, record.Outputs[record.Vout].Script) || bytes.Equal(test.Compiled, []byte("null")) {
			continue
		}
		var text string
		if err := json.Unmarshal(test.Compiled, &text); err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &fields); err != nil {
			t.Fatal(err)
		}
		tx := migrationRouteTransaction(record.Outputs)
		fields["outpoint"], _ = json.Marshal(tx.TxID().String() + "_" + strconv.FormatUint(uint64(record.Vout), 10))
		fields["admittedAt"], _ = json.Marshal(stamp.UTC().Format(time.RFC3339))
		if _, present := fields["vaultSats"]; present {
			fields["vaultSats"], _ = json.Marshal(record.Outputs[record.Vout].Satoshis)
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	return nil
}

func migrationCase(t testing.TB, file *differential.File, id string) differential.Case {
	t.Helper()
	for _, test := range file.Cases {
		if test.Kind == differential.KindQuery && test.ID == id {
			if !differential.Equal(test.Compiled, test.Declared) {
				t.Fatalf("%s is not a parity recording", id)
			}
			return test
		}
	}
	t.Fatalf("query recording %s is absent", id)
	return differential.Case{}
}

func assertMigrationRouteParity(t *testing.T, node *bootNode, fixtures map[string]*migrationRouteFixture) {
	t.Helper()
	for pair, fixture := range fixtures {
		fixture := fixture
		t.Run(pair, func(t *testing.T) {
			if fixture.offerOracle != nil {
				assertMigrationOfferRoutes(t, node, fixture)
				return
			}
			for _, test := range fixture.cases {
				for _, path := range []string{"/lookup", "/overlay/query"} {
					raw := migrationRouteQuery(t, node, path, fixture.declaration.Service, json.RawMessage(*test.Query))
					got := migrationRouteRecordIDs(t, path, raw, fixture)
					var want struct {
						Records []string `json:"records"`
					}
					if err := json.Unmarshal(test.Compiled, &want); err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(got, want.Records) {
						t.Fatalf("%s %s records=%v, compiled=%v", path, test.ID, got, want.Records)
					}
				}
			}
		})
	}
}

func assertMigrationOfferRoutes(t testing.TB, node *bootNode, fixture *migrationRouteFixture) {
	t.Helper()
	queries := []json.RawMessage{json.RawMessage(`{"list":"all"}`)}
	filtered, _ := json.Marshal(map[string]string{"maker": fixture.offerOracle.maker})
	queries = append(queries, filtered)
	for _, query := range queries {
		for _, path := range []string{"/lookup", "/overlay/query"} {
			raw := migrationRouteQuery(t, node, path, fixture.declaration.Service, query)
			outpoints := migrationRouteOutpoints(t, path, raw, fixture)
			encoded, _ := json.Marshal(outpoints)
			digest := sha256.Sum256(encoded)
			if len(outpoints) != fixture.offerOracle.count || hex.EncodeToString(digest[:]) != fixture.offerOracle.digest {
				t.Fatalf("%s offer count/hash=%d/%x, compiled=%d/%s", path, len(outpoints), digest, fixture.offerOracle.count, fixture.offerOracle.digest)
			}
		}
	}
}

func migrationRouteRecordIDs(t testing.TB, path string, raw []byte, fixture *migrationRouteFixture) []string {
	t.Helper()
	outpoints := migrationRouteOutpoints(t, path, raw, fixture)
	ids := make([]string, len(outpoints))
	for i, outpoint := range outpoints {
		id, ok := fixture.recordIDs[outpoint]
		if !ok {
			t.Fatalf("%s returned unknown outpoint %s", path, outpoint)
		}
		ids[i] = id
	}
	return ids
}

func migrationRouteOutpoints(t testing.TB, path string, raw []byte, fixture *migrationRouteFixture) []string {
	t.Helper()
	if path == "/overlay/query" {
		var answer struct {
			Outputs []struct {
				Txid     string          `json:"txid"`
				Vout     uint32          `json:"vout"`
				Metadata json.RawMessage `json:"metadata"`
			} `json:"outputs"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			t.Fatal(err)
		}
		result := make([]string, 0, len(answer.Outputs))
		for _, output := range answer.Outputs {
			key := migrationOutpointText(output.Txid, output.Vout)
			id := fixture.recordIDs[key]
			if fixture.offerOracle != nil && len(output.Metadata) != 0 {
				t.Fatalf("offer compatibility metadata=%s, want omitted", output.Metadata)
			}
			if want := fixture.compatibility[id]; want != nil && !differential.Equal(output.Metadata, want) {
				t.Fatalf("%s compatibility=%s, compiled=%s", id, output.Metadata, want)
			}
			result = append(result, key)
		}
		return result
	}
	var answer struct {
		Outputs []struct {
			BEEF        []byte `json:"beef"`
			OutputIndex uint32 `json:"outputIndex"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatal(err)
	}
	result := make([]string, 0, len(answer.Outputs))
	for _, output := range answer.Outputs {
		tx, err := transaction.NewTransactionFromBEEF(output.BEEF)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, migrationOutpointText(tx.TxID().String(), output.OutputIndex))
	}
	return result
}

func migrationOutpointText(txid string, vout uint32) string {
	return txid + ":" + strconv.FormatUint(uint64(vout), 10)
}

func loadMigrationRouteJSON(t testing.TB, name string, target any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "overlay", "declared", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatal(err)
	}
}

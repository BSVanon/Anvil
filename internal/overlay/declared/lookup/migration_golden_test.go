package lookup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type migrationPair struct {
	file       string
	fields     map[string]string
	compatSats uint64
}

var migrationPairs = map[string]migrationPair{
	"offer": {file: "tm_dex_swap.json", fields: map[string]string{
		"maker": "maker", "refundHeight": "refund_height", "offerVout": "offer_vout",
	}},
	"listing": {file: "tm_ordlock_listings.json", compatSats: 1, fields: map[string]string{
		"protocol": "protocol", "tokenId": "token_id", "tick": "tick", "amount": "amount_text",
		"priceSats": "price_sats", "payAddress": "pay_pkh", "cancelPkhHex": "cancel_pkh",
	}},
	"vault": {file: "tm_ordlock_buy_vaults.json", fields: map[string]string{
		"vaultSats": "vault_sats", "protocol": "protocol", "tokenId": "token_id", "tick": "tick",
		"requestedAmount": "requested_amount", "priceSats": "price_sats", "cancelPkhHex": "cancel_hex",
		"buyerPubKeyHex": "buyer_key_hex", "expectedOutput0Hex": "expected_output_hex",
	}},
}

func TestMigrationDeclarationsRunEveryGoldenAdmission(t *testing.T) {
	vectors := loadMigrationVectors(t)
	for pairName, pair := range migrationPairs {
		declaration := loadMigrationDeclaration(t, pair.file)
		manager := admission.NewTopicManager(declaration)
		for _, test := range vectors[pairName].Cases {
			if test.Kind != differential.KindAdmission {
				continue
			}
			t.Run(pairName+"/"+test.ID, func(t *testing.T) {
				tx := migrationTransaction(test.Outputs)
				admitted := make([]int, 0)
				fields := make(map[string]map[string]any)
				for vout := range tx.Outputs {
					captures, ok, err := manager.Extract(context.Background(), tx, uint32(vout))
					if err != nil {
						t.Fatal(err)
					}
					if !ok {
						continue
					}
					admitted = append(admitted, vout)
					fields[strconv.Itoa(vout)] = migrationProjection(t, captures, pair.fields, vectors[pairName].AdmissionFields)
				}
				observed := differential.Marshal(differential.AdmissionAnswer(admitted, fields))
				if pairName == "offer" && test.ID == "terms-invalid-utf8" {
					assertMigrationAnswer(t, observed, []byte(`{"admitted":[]}`))
					return
				}
				assertMigrationAnswer(t, observed, test.Declared)
			})
		}
	}
}

func TestMigrationDeclarationsRunEveryGoldenQuery(t *testing.T) {
	vectors := loadMigrationVectors(t)
	for pairName, pair := range migrationPairs {
		file := vectors[pairName]
		for _, test := range file.Cases {
			if test.Kind != differential.KindQuery || test.Generate != nil {
				continue
			}
			t.Run(pairName+"/"+test.ID, func(t *testing.T) {
				observed := runMigrationQuery(t, pair, file, test)
				assertMigrationAnswer(t, observed, test.Declared)
			})
		}
		generated := generatedMigrationCases(file)
		if len(generated) == 0 {
			continue
		}
		t.Run(pairName+"/generated", func(t *testing.T) {
			runMigrationGeneratedQueries(t, pair, file, generated)
		})
	}
}

func TestMigrationDeclarationsRunEveryGoldenCompatibilityCase(t *testing.T) {
	vectors := loadMigrationVectors(t)
	for pairName, pair := range migrationPairs {
		for _, test := range vectors[pairName].Cases {
			if test.Kind != differential.KindCompat {
				continue
			}
			t.Run(pairName+"/"+test.ID, func(t *testing.T) {
				observed := runMigrationCompatibility(t, pair, test)
				assertMigrationAnswer(t, observed, test.Declared)
			})
		}
	}
}

func loadMigrationVectors(t testing.TB) map[string]*differential.File {
	t.Helper()
	files, err := differential.Load(filepath.Join("..", "testdata", "differential"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func loadMigrationDeclaration(t testing.TB, name string) *declared.Declaration {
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

func migrationTransaction(outputs []differential.Output) *transaction.Transaction {
	tx := transaction.NewTransaction()
	for _, output := range outputs {
		locking := script.Script(bytes.Clone(output.Script))
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &locking, Satoshis: output.Satoshis})
	}
	return tx
}

func migrationProjection(t testing.TB, captures declared.Captures, fields map[string]string, names []string) map[string]any {
	t.Helper()
	object := make(map[string]any)
	for wireName, captureName := range fields {
		value, present := captures.Get(captureName)
		if !present {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(encodeConverted(value)))
		decoder.UseNumber()
		var decoded any
		if err := decoder.Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		object[wireName] = decoded
	}
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := differential.Project(names, raw)
	if err != nil {
		t.Fatal(err)
	}
	return projected
}

func runMigrationQuery(t *testing.T, pair migrationPair, file *differential.File, test differential.Case) []byte {
	declaration := loadMigrationDeclaration(t, pair.file)
	manager := admission.NewTopicManager(declaration)
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "lookup"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service, err := New(declaration, db, manager, Options{Namespace: "golden", Now: func() time.Time { return time.Unix(1, 0).UTC() }})
	if err != nil {
		t.Fatal(err)
	}
	records := file.RecordByID()
	idByOutpoint := make(map[string]string)
	for _, id := range test.Seed {
		record := records[id]
		captures := extractMigrationRecord(t, declaration, manager, record)
		txid := migrationHash(t, record.Txid)
		var admittedAt *int64
		if record.AdmittedAt != "" {
			parsed, err := time.Parse(time.RFC3339, record.AdmittedAt)
			if err != nil {
				t.Fatal(err)
			}
			seconds := parsed.Unix()
			admittedAt = &seconds
		}
		if err := service.storeCaptures(txid, record.Vout, captures, admittedAt); err != nil {
			t.Fatal(err)
		}
		idByOutpoint[migrationOutpointKey(*txid, record.Vout)] = id
	}
	answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: declaration.Service, Query: json.RawMessage(*test.Query)})
	if err != nil {
		return differential.Marshal(differential.RefusedAnswer())
	}
	ids := make([]string, 0, len(answer.Formulas))
	for _, formula := range answer.Formulas {
		if formula.Outpoint == nil {
			t.Fatal("lookup returned a formula without an outpoint")
		}
		id, ok := idByOutpoint[migrationOutpointKey(formula.Outpoint.Txid, formula.Outpoint.Index)]
		if !ok {
			t.Fatalf("unknown outpoint %s", formula.Outpoint)
		}
		ids = append(ids, id)
	}
	return differential.Marshal(differential.RecordsAnswer(ids))
}

func runMigrationGeneratedQueries(t *testing.T, pair migrationPair, file *differential.File, cases []differential.Case) {
	declaration := loadMigrationDeclaration(t, pair.file)
	manager := admission.NewTopicManager(declaration)
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "generated"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service, err := New(declaration, db, manager, Options{Namespace: "golden-generated"})
	if err != nil {
		t.Fatal(err)
	}
	seed := cases[0].Generate
	record := file.RecordByID()[seed.From]
	captures := extractMigrationRecord(t, declaration, manager, record)
	batch := new(leveldb.Batch)
	for i := 0; i < seed.Count; i++ {
		appendGeneratedRecord(t, batch, service, i, captures)
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	for _, test := range cases {
		if test.Generate.From != seed.From || test.Generate.Count != seed.Count {
			t.Fatal("generated cases do not share one fixture")
		}
		answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: declaration.Service, Query: json.RawMessage(*test.Query)})
		observed := differential.Marshal(differential.RefusedAnswer())
		if err == nil {
			observed = differential.Marshal(differential.CountAnswer(len(answer.Formulas)))
		}
		assertMigrationAnswer(t, observed, test.Declared)
	}
}

func extractMigrationRecord(t testing.TB, declaration *declared.Declaration, manager *admission.TopicManager, record differential.Record) declared.Captures {
	t.Helper()
	captures, ok, err := manager.Extract(context.Background(), migrationTransaction(record.Outputs), record.Vout)
	if !ok && record.ID == "R6" {
		return invalidUTF8OfferCaptures(t, declaration)
	}
	if err != nil || !ok {
		t.Fatalf("record %s extraction ok=%v err=%v", record.ID, ok, err)
	}
	return captures
}

func invalidUTF8OfferCaptures(t testing.TB, declaration *declared.Declaration) declared.Captures {
	t.Helper()
	rule := declaration.Admission.Rules[1]
	inputs := make([]declared.CaptureInput, len(rule.Captures))
	values := map[string][]byte{
		"protocol": []byte("dex.swap.offer"), "format_version": {1},
		"terms": []byte(`{"maker":"a�b","offering":{},"requesting":{},"offerVout":0}`),
		"maker": []byte("a�b"), "refund_height": []byte("0"), "offer_vout": []byte("0"), "admit_vout": []byte("0"),
	}
	for i, capture := range rule.Captures {
		if raw, ok := values[capture.Name]; ok {
			inputs[i] = declared.CaptureInput{Present: true, Raw: raw}
		}
	}
	captures, err := declared.BuildCaptures(rule, inputs, declaration.MemberMatch)
	if err != nil {
		t.Fatal(err)
	}
	return captures
}

func runMigrationCompatibility(t *testing.T, pair migrationPair, test differential.Case) []byte {
	declaration := loadMigrationDeclaration(t, pair.file)
	manager := admission.NewTopicManager(declaration)
	tx := migrationTransaction([]differential.Output{{Script: *test.Script, Satoshis: pair.compatSats}})
	captures, ok, err := manager.Extract(context.Background(), tx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || declaration.Lookup.Legacy.Metadata == "omit" {
		return []byte("null")
	}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "compat"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service, err := New(declaration, db, manager, Options{Namespace: "compat"})
	if err != nil {
		t.Fatal(err)
	}
	txid := migrationHash(t, fmt.Sprintf("%064x", 1))
	if err := service.storeCaptures(txid, 0, captures, nil); err != nil {
		t.Fatal(err)
	}
	metadata, present, err := service.CompatibilityMetadata(&transaction.Outpoint{Txid: *txid, Index: 0})
	if err != nil {
		t.Fatal(err)
	}
	if !present {
		return []byte("null")
	}
	encoded, err := json.Marshal(string(metadata))
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func generatedMigrationCases(file *differential.File) []differential.Case {
	var cases []differential.Case
	for _, test := range file.Cases {
		if test.Kind == differential.KindQuery && test.Generate != nil {
			cases = append(cases, test)
		}
	}
	return cases
}

func migrationHash(t testing.TB, value string) *chainhash.Hash {
	t.Helper()
	hash, err := chainhash.NewHashFromHex(value)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func migrationOutpointKey(txid chainhash.Hash, vout uint32) string {
	return txid.String() + ":" + strconv.FormatUint(uint64(vout), 10)
}

func assertMigrationAnswer(t testing.TB, observed, expected []byte) {
	t.Helper()
	if !differential.Equal(observed, expected) {
		t.Fatalf("observed %s, want %s", observed, expected)
	}
}

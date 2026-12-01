package lookups

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// differentialDir holds the golden differential vector files. This verifier
// seeds a temporary store through the compiled lookup service's backfill path
// with the metadata compiled admission produced for each record, runs the
// compiled lookup over every query case and requires the observed answer to
// equal the case's compiled column.
const differentialDir = "../declared/testdata/differential"

// generatedStringLimit empties longer string members in generated copies so a
// store of 100001 copies stays small; no query reads those members.
const generatedStringLimit = 256

type differentialService interface {
	Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error)
	BackfillFromLegacyMetadata(*transaction.Outpoint, json.RawMessage) error
}

type queryPair struct {
	admitter interface {
		Admit([]byte, []overlay.AdmittedOutput) (*overlay.AdmittanceInstructions, error)
	}
	open    func(*leveldb.DB) differentialService
	service string
	prefix  string
	stamped bool // the stored entry carries its outpoint and admittedAt text
}

func queryPairs() map[string]queryPair {
	return map[string]queryPair{
		"offer": {topics.NewDEXSwapTopicManager(), func(db *leveldb.DB) differentialService {
			return NewDEXSwapLookupService(db)
		}, topics.DEXSwapLookupServiceName, dexSwapItemPrefix, false},
		"listing": {topics.NewOrdLockTopicManager(), func(db *leveldb.DB) differentialService {
			return NewOrdLockLookupService(db)
		}, topics.OrdLockLookupServiceName, ordLockItemPrefix, true},
		"vault": {topics.NewOrdLockBuyTopicManager(), func(db *leveldb.DB) differentialService {
			return NewOrdLockBuyLookupService(db)
		}, topics.OrdLockBuyLookupServiceName, ordLockBuyItemPrefix, true},
	}
}

func TestCompiledDifferentialQueries(t *testing.T) {
	files, err := differential.Load(differentialDir)
	if err != nil {
		t.Fatalf("load vectors: %v", err)
	}
	pairs := queryPairs()
	if len(files) != len(pairs) {
		t.Fatalf("vector files=%d, want %d", len(files), len(pairs))
	}
	generated := map[string]*leveldb.DB{}
	for name, file := range files {
		pair, ok := pairs[name]
		if !ok || file.Pair != name {
			t.Fatalf("vector file %q (pair %q) has no compiled pair", name, file.Pair)
		}
		metadata := recordMetadata(t, pair, file)
		for _, c := range file.Cases {
			if c.Kind != differential.KindQuery {
				continue
			}
			var db *leveldb.DB
			if c.Generate != nil {
				if len(c.Seed) != 0 {
					t.Fatalf("%s/%s: a generated case seeds only copies", name, c.ID)
				}
				cacheKey := fmt.Sprintf("%s/%s/%d", name, c.Generate.From, c.Generate.Count)
				if generated[cacheKey] == nil {
					generated[cacheKey] = generatedStore(t, pair, metadata, *c.Generate)
				}
				db = generated[cacheKey]
			}
			t.Run(name+"/"+c.ID, func(t *testing.T) {
				if c.Unrunnable != nil {
					if c.Unrunnable.Reason == "" || c.Unrunnable.Where == "" {
						t.Fatal("unrunnable case needs a reason and a file:line")
					}
					t.Skip(c.Unrunnable.Reason)
				}
				if c.Query == nil {
					t.Fatal("query case has no query")
				}
				if db == nil {
					db = seededStore(t, pair, file, metadata, c.Seed)
				}
				observed := differential.Marshal(observedQuery(t, pair, file, db, c))
				if !differential.Equal(observed, c.Compiled) {
					t.Fatalf("observed %s\ncompiled column %s", observed, c.Compiled)
				}
			})
		}
	}
}

// recordMetadata runs compiled admission over each record's transaction and
// keeps the metadata of the record's output, stamped with the record's
// outpoint and admission time where the stored entry carries them.
func recordMetadata(t *testing.T, pair queryPair, file *differential.File) map[string]json.RawMessage {
	t.Helper()
	out := make(map[string]json.RawMessage, len(file.Records))
	for _, record := range file.Records {
		tx := transaction.NewTransaction()
		for _, output := range record.Outputs {
			locking := script.Script(output.Script)
			tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
		}
		instructions, err := pair.admitter.Admit(tx.Bytes(), nil)
		if err != nil || instructions == nil {
			t.Fatalf("record %s: compiled admission refused it (err=%v)", record.ID, err)
		}
		metadata, ok := instructions.OutputMetadata[int(record.Vout)]
		if !ok {
			t.Fatalf("record %s: output %d was not admitted", record.ID, record.Vout)
		}
		if pair.stamped {
			metadata = restamp(t, metadata, fmt.Sprintf("%s_%d", record.Txid, record.Vout), &record.AdmittedAt, 0)
		}
		out[record.ID] = metadata
	}
	return out
}

// restamp sets the outpoint member, the admittedAt member when given, and
// empties string members longer than limit when limit is positive.
func restamp(t *testing.T, metadata json.RawMessage, outpoint string, admittedAt *string, limit int) json.RawMessage {
	t.Helper()
	var members map[string]json.RawMessage
	if err := json.Unmarshal(metadata, &members); err != nil {
		t.Fatalf("metadata: %v", err)
	}
	if limit > 0 {
		for name, value := range members {
			if len(value) > limit+2 && value[0] == '"' {
				members[name] = json.RawMessage(`""`)
			}
		}
	}
	members["outpoint"] = mustMarshalJSON(t, outpoint)
	if admittedAt != nil {
		members["admittedAt"] = mustMarshalJSON(t, *admittedAt)
	}
	return mustMarshalJSON(t, members)
}

func seededStore(t *testing.T, pair queryPair, file *differential.File, metadata map[string]json.RawMessage, seed []string) *leveldb.DB {
	t.Helper()
	db := newLookupDB(t)
	records := file.RecordByID()
	service := pair.open(db)
	for _, id := range seed {
		record, ok := records[id]
		if !ok {
			t.Fatalf("seed names unknown record %q", id)
		}
		if err := service.BackfillFromLegacyMetadata(recordOutpoint(t, record.Txid, record.Vout), metadata[id]); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	return db
}

// generatedStore backfills the template record once, then writes Count copies
// of its stored bytes under the txids 1..Count in 64-digit hex at output 0.
func generatedStore(t *testing.T, pair queryPair, metadata map[string]json.RawMessage, generate differential.Generate) *leveldb.DB {
	t.Helper()
	template, ok := metadata[generate.From]
	if !ok || generate.Count < 1 {
		t.Fatalf("generate %+v: unknown record or count", generate)
	}
	db := newLookupDB(t)
	scratch := recordOutpoint(t, fmt.Sprintf("%064x", 0), 0)
	if err := pair.open(db).BackfillFromLegacyMetadata(scratch, template); err != nil {
		t.Fatalf("generate template: %v", err)
	}
	scratchKey := itemKey(pair.prefix, &scratch.Txid, 0)
	stored, err := db.Get(scratchKey, nil)
	if err != nil {
		t.Fatalf("generate template read: %v", err)
	}
	if err := db.Delete(scratchKey, nil); err != nil {
		t.Fatalf("generate template delete: %v", err)
	}
	batch := new(leveldb.Batch)
	for i := 1; i <= generate.Count; i++ {
		txid := fmt.Sprintf("%064x", i)
		body := json.RawMessage(stored)
		if pair.stamped {
			body = restamp(t, stored, txid+"_0", nil, generatedStringLimit)
		}
		batch.Put([]byte(pair.prefix+txid+":0"), body)
		if batch.Len() == 10000 || i == generate.Count {
			if err := db.Write(batch, nil); err != nil {
				t.Fatalf("generate write: %v", err)
			}
			batch.Reset()
		}
	}
	return db
}

func recordOutpoint(t *testing.T, txid string, vout uint32) *transaction.Outpoint {
	t.Helper()
	hash, err := chainhash.NewHashFromHex(txid)
	if err != nil || hash.String() != txid {
		t.Fatalf("record txid %q: %v", txid, err)
	}
	return &transaction.Outpoint{Txid: *hash, Index: vout}
}

func observedQuery(t *testing.T, pair queryPair, file *differential.File, db *leveldb.DB, c differential.Case) map[string]any {
	t.Helper()
	answer, err := pair.open(db).Lookup(context.Background(), &lookup.LookupQuestion{
		Service: pair.service,
		Query:   json.RawMessage(*c.Query),
	})
	if err != nil {
		return differential.RefusedAnswer()
	}
	if answer == nil || answer.Type != lookup.AnswerTypeFormula {
		t.Fatalf("unexpected compiled answer %+v", answer)
	}
	if c.Generate != nil {
		return differential.CountAnswer(len(answer.Formulas))
	}
	byOutpoint := make(map[string]string, len(file.Records))
	for _, record := range file.Records {
		byOutpoint[record.Txid+":"+strconv.FormatUint(uint64(record.Vout), 10)] = record.ID
	}
	ids := make([]string, 0, len(answer.Formulas))
	for _, formula := range answer.Formulas {
		key := formula.Outpoint.Txid.String() + ":" + strconv.FormatUint(uint64(formula.Outpoint.Index), 10)
		id, ok := byOutpoint[key]
		if !ok {
			t.Fatalf("compiled answer names unseeded outpoint %s", key)
		}
		ids = append(ids, id)
	}
	return differential.RecordsAnswer(ids)
}

// TestCompiledSwapAdmittedAtIsUnixSeconds observes the stored admission time
// of the compiled offer service on both the admitted and backfill paths: an
// integer count of whole Unix seconds taken when the record is stored.
func TestCompiledSwapAdmittedAtIsUnixSeconds(t *testing.T) {
	db := newLookupDB(t)
	svc := NewDEXSwapLookupService(db)
	before := time.Now().Unix()
	if err := svc.OutputAdmittedByTopic(context.Background(), buildDEXSwapAdmitPayload(t, "m", "a", "b")); err != nil {
		t.Fatalf("admit: %v", err)
	}
	backfill := recordOutpoint(t, fmt.Sprintf("%064x", 7), 0)
	if err := svc.BackfillFromLegacyMetadata(backfill, json.RawMessage(`{"maker":"m"}`)); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	after := time.Now().Unix()
	seen := 0
	iter := db.NewIterator(nil, nil)
	defer iter.Release()
	for iter.Next() {
		var item struct {
			AdmittedAt json.RawMessage `json:"admitted_at"`
		}
		if err := json.Unmarshal(iter.Value(), &item); err != nil {
			t.Fatalf("item: %v", err)
		}
		seconds, err := strconv.ParseInt(string(item.AdmittedAt), 10, 64)
		if err != nil || seconds < before || seconds > after {
			t.Fatalf("admitted_at=%s outside [%d,%d] (err=%v)", item.AdmittedAt, before, after, err)
		}
		seen++
	}
	if seen != 2 {
		t.Fatalf("stored items=%d, want 2", seen)
	}
}

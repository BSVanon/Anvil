package topics_test

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// differentialDir holds the golden differential vector files. This verifier
// runs the compiled admission and compatibility code over every admission and
// compat case and requires the observed answer to equal the case's compiled
// column. Query cases are verified in the lookups package.
const differentialDir = "../declared/testdata/differential"

type compiledAdmitter interface {
	Admit(txData []byte, previousUTXOs []overlay.AdmittedOutput) (*overlay.AdmittanceInstructions, error)
}

type compiledPair struct {
	manager     compiledAdmitter
	service     string
	declaration string
	compatSats  uint64
	runtime     bool
}

func compiledPairs() map[string]compiledPair {
	return map[string]compiledPair{
		"offer":   {topics.NewDEXSwapTopicManager(), topics.DEXSwapLookupServiceName, "tm_dex_swap.json", 0, false},
		"listing": {topics.NewOrdLockTopicManager(), topics.OrdLockLookupServiceName, "tm_ordlock_listings.json", 1, true},
		"vault":   {topics.NewOrdLockBuyTopicManager(), topics.OrdLockBuyLookupServiceName, "tm_ordlock_buy_vaults.json", 0, true},
	}
}

func loadDifferentialFiles(t testing.TB) map[string]*differential.File {
	t.Helper()
	files, err := differential.Load(differentialDir)
	if err != nil {
		t.Fatalf("load vectors: %v", err)
	}
	pairs := compiledPairs()
	if len(files) != len(pairs) {
		t.Fatalf("vector files=%d, want %d", len(files), len(pairs))
	}
	for name, file := range files {
		if _, ok := pairs[name]; !ok || file.Pair != name {
			t.Fatalf("vector file %q (pair %q) has no compiled pair", name, file.Pair)
		}
	}
	return files
}

func TestCompiledDifferentialAdmissionAndCompat(t *testing.T) {
	pairs := compiledPairs()
	for name, file := range loadDifferentialFiles(t) {
		pair := pairs[name]
		for _, c := range file.Cases {
			if c.Kind == differential.KindQuery {
				continue
			}
			t.Run(name+"/"+c.ID, func(t *testing.T) {
				if c.Unrunnable != nil {
					if c.Unrunnable.Reason == "" || c.Unrunnable.Where == "" {
						t.Fatal("unrunnable case needs a reason and a file:line")
					}
					t.Skip(c.Unrunnable.Reason)
				}
				var observed []byte
				switch c.Kind {
				case differential.KindAdmission:
					observed = differential.Marshal(observedAdmission(t, pair.manager, file.AdmissionFields, c.Outputs))
				case differential.KindCompat:
					if c.Script == nil {
						t.Fatal("compat case has no script")
					}
					if pair.runtime && !bytes.Equal(c.Compiled, []byte("null")) {
						observed = observedRuntimeCompat(t, pair, *c.Script)
						assertRecordedRuntimeCompat(t, observed, c.Compiled)
						return
					}
					observed = observedCompat(t, pair.service, *c.Script)
				default:
					t.Fatalf("unknown kind %q", c.Kind)
				}
				if !differential.Equal(observed, c.Compiled) {
					t.Fatalf("observed %s\ncompiled column %s", observed, c.Compiled)
				}
			})
		}
	}
}

func differentialTx(outputs []differential.Output) []byte {
	tx := transaction.NewTransaction()
	for _, output := range outputs {
		locking := script.Script(output.Script)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
	}
	return tx.Bytes()
}

func observedAdmission(t *testing.T, manager compiledAdmitter, names []string, outputs []differential.Output) map[string]any {
	t.Helper()
	instructions, err := manager.Admit(differentialTx(outputs), nil)
	if err != nil {
		t.Fatalf("compiled admit: %v", err)
	}
	if instructions == nil {
		return differential.AdmissionAnswer(nil, nil)
	}
	fields := make(map[string]map[string]any, len(instructions.OutputsToAdmit))
	for _, vout := range instructions.OutputsToAdmit {
		metadata, ok := instructions.OutputMetadata[vout]
		if !ok {
			t.Fatalf("admitted output %d has no metadata", vout)
		}
		projected, err := differential.Project(names, metadata)
		if err != nil {
			t.Fatalf("project output %d: %v", vout, err)
		}
		fields[strconv.Itoa(vout)] = projected
	}
	return differential.AdmissionAnswer(instructions.OutputsToAdmit, fields)
}

// observedCompat is the exact compatibility answer text as a JSON string, or
// null when the compiled parser gives no answer.
func observedCompat(t *testing.T, service string, scriptBytes []byte) []byte {
	t.Helper()
	parser, ok := legacyshim.DefaultParsers()[service]
	if !ok {
		t.Fatalf("no compiled compatibility parser for %s", service)
	}
	raw, err := parser(scriptBytes)
	if err != nil {
		t.Fatalf("compiled compatibility parser: %v", err)
	}
	if raw == nil {
		return []byte("null")
	}
	return differential.Marshal(string(raw))
}

// observedRuntimeCompat admits through the compiled manager so both runtime
// fields are values compiled code emitted. The declared lookup receives the
// same emitted admission second and must reproduce the bytes exactly.
func observedRuntimeCompat(t *testing.T, pair compiledPair, scriptBytes []byte) []byte {
	t.Helper()
	locking := script.Script(scriptBytes)
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: pair.compatSats, LockingScript: &locking})
	instructions, err := pair.manager.Admit(tx.Bytes(), nil)
	if err != nil || instructions == nil || len(instructions.OutputsToAdmit) != 1 {
		t.Fatalf("compiled runtime admission=%+v err=%v", instructions, err)
	}
	raw := instructions.OutputMetadata[instructions.OutputsToAdmit[0]]
	var runtime struct {
		AdmittedAt string `json:"admittedAt"`
	}
	if err := json.Unmarshal(raw, &runtime); err != nil {
		t.Fatal(err)
	}
	stamp, err := time.Parse(time.RFC3339, runtime.AdmittedAt)
	if err != nil || runtime.AdmittedAt == "" {
		t.Fatalf("compiled admittedAt=%q: %v", runtime.AdmittedAt, err)
	}
	data, err := migration.FS.ReadFile(pair.declaration)
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := declared.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	declarative, err := declaredlookup.New(declaration, db, admission.NewTopicManager(declaration), declaredlookup.Options{Namespace: "compiled-runtime"})
	if err != nil {
		t.Fatal(err)
	}
	seconds := stamp.Unix()
	if err := declarative.Reindex(context.Background(), &declaredlookup.SliceIterator{Items: []declaredlookup.ReindexItem{{Transaction: tx, Vout: 0, AdmissionTime: &seconds}}}); err != nil {
		t.Fatal(err)
	}
	outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	got, present, err := declarative.CompatibilityMetadata(outpoint)
	if err != nil || !present {
		t.Fatalf("declared compatibility present=%v err=%v", present, err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("declared metadata=%s\ncompiled metadata=%s", got, raw)
	}
	return differential.Marshal(string(raw))
}

func assertRecordedRuntimeCompat(t testing.TB, observed, recorded json.RawMessage) {
	t.Helper()
	var observedText, recordedText string
	if err := json.Unmarshal(observed, &observedText); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recorded, &recordedText); err != nil {
		t.Fatal(err)
	}
	var observedMembers, recordedMembers map[string]json.RawMessage
	if err := json.Unmarshal([]byte(observedText), &observedMembers); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(recordedText), &recordedMembers); err != nil {
		t.Fatal(err)
	}
	for _, members := range []map[string]json.RawMessage{observedMembers, recordedMembers} {
		var admittedAt string
		if err := json.Unmarshal(members["admittedAt"], &admittedAt); err != nil || admittedAt == "" {
			t.Fatalf("recorded runtime metadata has invalid admittedAt: %s", members["admittedAt"])
		}
		delete(members, "admittedAt")
	}
	if !differential.Equal(differential.Marshal(observedMembers), differential.Marshal(recordedMembers)) {
		t.Fatalf("compiled runtime metadata=%s\nrecorded metadata=%s", observed, recorded)
	}
}

// TestCompiledAdmittedAtIsWholeUTCSeconds observes the admission time the
// compiled listing and vault topics stamp: RFC 3339 text in UTC with whole
// seconds, the input the declared migration time conversion is defined over.
func TestCompiledAdmittedAtIsWholeUTCSeconds(t *testing.T) {
	files := loadDifferentialFiles(t)
	pairs := compiledPairs()
	shape := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
	for _, test := range []struct{ file, id string }{{"listing", "compat-fixture"}, {"vault", "compat-known-vault"}} {
		var scriptBytes []byte
		for _, c := range files[test.file].Cases {
			if c.ID == test.id && c.Script != nil {
				scriptBytes = *c.Script
			}
		}
		if scriptBytes == nil {
			t.Fatalf("%s: case %s not found", test.file, test.id)
		}
		before := time.Now().Unix()
		tx := differentialTx([]differential.Output{{Script: scriptBytes, Satoshis: 1}})
		instructions, err := pairs[test.file].manager.Admit(tx, nil)
		if err != nil || instructions == nil || len(instructions.OutputsToAdmit) != 1 {
			t.Fatalf("%s: admit=%+v err=%v", test.file, instructions, err)
		}
		after := time.Now().Unix()
		var entry struct {
			AdmittedAt string `json:"admittedAt"`
		}
		if err := json.Unmarshal(instructions.OutputMetadata[0], &entry); err != nil {
			t.Fatalf("%s: metadata: %v", test.file, err)
		}
		stamped, err := time.Parse(time.RFC3339, entry.AdmittedAt)
		if !shape.MatchString(entry.AdmittedAt) || err != nil {
			t.Fatalf("%s: admittedAt=%q err=%v", test.file, entry.AdmittedAt, err)
		}
		if stamped.Unix() < before || stamped.Unix() > after {
			t.Fatalf("%s: admittedAt=%q outside [%d,%d]", test.file, entry.AdmittedAt, before, after)
		}
	}
}

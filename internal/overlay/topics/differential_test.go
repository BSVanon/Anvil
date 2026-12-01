package topics_test

import (
	"encoding/json"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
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
	manager compiledAdmitter
	service string
}

func compiledPairs() map[string]compiledPair {
	return map[string]compiledPair{
		"offer":   {topics.NewDEXSwapTopicManager(), topics.DEXSwapLookupServiceName},
		"listing": {topics.NewOrdLockTopicManager(), topics.OrdLockLookupServiceName},
		"vault":   {topics.NewOrdLockBuyTopicManager(), topics.OrdLockBuyLookupServiceName},
	}
}

func loadDifferentialFiles(t *testing.T) map[string]*differential.File {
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

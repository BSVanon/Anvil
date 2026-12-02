package lookup

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type fixtureExtractor struct{ rule declared.Rule }

func (f fixtureExtractor) Extract(_ context.Context, tx *transaction.Transaction, vout uint32) (declared.Captures, bool, error) {
	if tx == nil || int(vout) >= len(tx.Outputs) || tx.Outputs[vout].LockingScript == nil {
		return declared.Captures{}, false, nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(tx.Outputs[vout].LockingScript.Bytes(), &object) != nil {
		return declared.Captures{}, false, nil
	}
	inputs := make([]declared.CaptureInput, len(f.rule.Captures))
	for i, named := range f.rule.Captures {
		raw, ok := object[named.Name]
		if !ok {
			continue
		}
		inputs[i].Present = true
		if named.Capture.Type == "utf8" {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return declared.Captures{}, false, nil
			}
			inputs[i].Raw = []byte(text)
		} else {
			inputs[i].Raw = raw
		}
	}
	captures, err := declared.BuildCaptures(f.rule, inputs)
	return captures, err == nil, err
}

func fixtureDeclaration() *declared.Declaration {
	rule := declared.Rule{Name: "fixture", Captures: declared.CaptureSet{
		{Name: "tag", Capture: declared.Capture{Type: "utf8"}},
		{Name: "group", Capture: declared.Capture{Type: "utf8"}},
		{Name: "rank", Capture: declared.Capture{Type: "int"}},
		{Name: "expiry", Capture: declared.Capture{Type: "int", Optional: true}},
	}}
	byTag, byGroup := "by_tag", "by_group"
	require := false
	return &declared.Declaration{
		MemberMatch: declared.MemberMatchExact,
		Manager:     "tm_test", Service: "ls_test", Version: "1.0.0", Documentation: "test",
		Metadata:  declared.Metadata{Name: "Test", ShortDescription: "Test service"},
		Admission: declared.Admission{Rules: []declared.Rule{rule}, SpentInputs: "remove"},
		Lookup: declared.Lookup{
			Record: []string{"tag", "group", "rank", "expiry"},
			Indexes: []declared.Index{
				{Name: byTag, Capture: "tag", Mode: "lower", Normalize: "ascii_lower"},
				{Name: byGroup, Capture: "group", Mode: "exact", Normalize: "none"},
			},
			Selectors: []declared.Selector{
				{Field: "tag", Type: "string", Index: &byTag, Match: "exact", Presence: "nonempty", Normalize: "ascii_lower"},
				{Field: "group", Type: "string", Index: &byGroup, Match: "exact", Presence: "nonempty", Normalize: "none"},
			},
			Combine: "and", RequireSelector: &require, UnknownFields: "refuse", Exclusive: [][]string{},
			Order:  declared.Order{Mode: "admitted_desc", Tie: "primary_key_lex"},
			Paging: &declared.Paging{LimitField: "limit", OffsetField: "offset", Default: 100, Max: 500, Coerce: "refuse"},
			Legacy: declared.Legacy{Metadata: "omit"},
		},
	}
}

func fixtureTx(t testing.TB, objects ...string) *transaction.Transaction {
	t.Helper()
	tx := transaction.NewTransaction()
	for _, object := range objects {
		locking := script.Script([]byte(object))
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &locking, Satoshis: 1})
	}
	return tx
}

func fixtureBEEF(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func fixtureDB(t testing.TB) (*leveldb.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lookup")
	db, err := leveldb.OpenFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return db, path
}

func fixtureService(t testing.TB, db *leveldb.DB, declaration *declared.Declaration, options Options) *LookupService {
	t.Helper()
	if options.Namespace == "" {
		options.Namespace = "fixture"
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Unix(100, 0).UTC() }
	}
	service, err := NewLookupService(declaration, db, fixtureExtractor{rule: declaration.Admission.Rules[0]}, options)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func admitFixture(t testing.TB, service *LookupService, tx *transaction.Transaction, vout uint32) {
	t.Helper()
	err := service.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{
		Topic: service.declaration.Manager, OutputIndex: vout, AtomicBEEF: fixtureBEEF(t, tx),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func lookupFixture(t testing.TB, service *LookupService, query string) ([]string, error) {
	t.Helper()
	answer, err := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: service.declaration.Service, Query: json.RawMessage(query)})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(answer.Formulas))
	for _, formula := range answer.Formulas {
		ids = append(ids, formula.Outpoint.String())
	}
	return ids, nil
}

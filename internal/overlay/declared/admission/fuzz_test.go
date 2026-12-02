package admission

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func FuzzAdmissionValidDeclarations(f *testing.F) {
	paths, err := filepath.Glob(filepath.Join("..", "testdata", "valid", "*.json"))
	if err != nil {
		f.Fatal(err)
	}
	managers := make([]*TopicManager, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			f.Fatal(err)
		}
		declaration, err := declared.Parse(data)
		if err != nil {
			f.Fatal(err)
		}
		managers = append(managers, NewTopicManager(declaration))
	}
	f.Add([]byte{0x51})
	f.Add([]byte{0, 0x6a, 1, 'x'})
	f.Add([]byte{0x4c})
	f.Fuzz(func(t *testing.T, lockingBytes []byte) {
		locking := script.Script(append([]byte(nil), lockingBytes...))
		tx := transactionWithOutputVariants(lockingBytes, &locking)
		for _, manager := range managers {
			for vout := range tx.Outputs {
				_, _, err := manager.Extract(context.Background(), tx, uint32(vout))
				if err != nil && !fixedEngineError(err) {
					t.Fatalf("non-fixed error: %T %v", err, err)
				}
			}
		}
	})
}

func FuzzHostileTransactions(f *testing.F) {
	hexPart := "51"
	manager := NewTopicManager(minimalDeclaration(declared.Rule{
		Name:   "hostile",
		Script: declared.Script{Template: &declared.TemplateScript{Parts: []declared.TemplatePart{{Hex: &hexPart}}, Trailing: "any"}},
		Admit:  declared.Admit{Output: "self"},
	}))
	f.Add([]byte{})
	f.Add([]byte{0xff, 0, 0x51})
	f.Fuzz(func(t *testing.T, data []byte) {
		var locking *script.Script
		if len(data) == 0 || data[0]&1 == 0 {
			value := script.Script(append([]byte(nil), data...))
			locking = &value
		}
		tx := transactionWithOutputVariants(data, locking)
		matches, err := manager.evaluate(context.Background(), tx)
		if err != nil && !fixedEngineError(err) {
			t.Fatalf("non-fixed error: %T %v", err, err)
		}
		for _, match := range matches {
			if int(match.target) >= len(tx.Outputs) {
				t.Fatalf("out-of-range target %d", match.target)
			}
		}
	})
}

func FuzzCryptoChecks(f *testing.F) {
	signedDeclaration := loadDeclaration(f, "tm_test_signed.json")
	certificateDeclaration := loadDeclaration(f, "tm_test_certificate.json")
	rules := []declared.Rule{
		signedDeclaration.Admission.Rules[0],
		certificateDeclaration.Admission.Rules[0],
	}
	fixtures := loadTypeScriptFixtures(f)
	for _, fixture := range fixtures {
		rules = append(rules, typescriptFixtureRule(f, fixture))
	}
	declaration := minimalDeclaration(rules[0])
	declaration.Admission.Rules = rules
	manager := NewTopicManager(declaration)

	signedGood, signedBad := signedTransactionsTB(f)
	certificateGood, certificateBad := certificateTransactionsTB(f)
	goodSeeds := [][]byte{
		[]byte(*signedGood.Outputs[0].LockingScript),
		[]byte(*certificateGood.Outputs[0].LockingScript),
	}
	seeds := append([][]byte{}, goodSeeds...)
	seeds = append(seeds,
		[]byte(*signedBad.Outputs[0].LockingScript),
		[]byte(*certificateBad.Outputs[0].LockingScript),
	)
	for _, fixture := range fixtures {
		scriptBytes := fixtureScript(f, fixture)
		matched, ok := matchPushDrop(scriptBytes, declared.FieldScript{FieldsMin: 3, FieldsMax: 3})
		if !ok {
			f.Fatal("TypeScript fuzz seed did not decode")
		}
		goodSeeds = append(goodSeeds, scriptBytes)
		seeds = append(seeds, scriptBytes,
			mutateFixtureField(f, scriptBytes, matched.fields[2]),
			mutateFixtureField(f, scriptBytes, matched.fields[1]))
	}
	for _, scriptBytes := range goodSeeds {
		if _, admitted, err := manager.Extract(context.Background(), transactionWithScripts(scriptBytes), 0); err != nil || !admitted {
			f.Fatalf("good crypto seed admitted = %v, err = %v", admitted, err)
		}
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, lockingBytes []byte) {
		locking := script.Script(append([]byte(nil), lockingBytes...))
		tx := transactionWithOutputVariants(lockingBytes, &locking)
		if _, err := manager.evaluate(context.Background(), tx); err != nil && !fixedEngineError(err) {
			t.Fatalf("non-fixed error: %T %v", err, err)
		}
	})
}

func transactionWithOutputVariants(data []byte, locking *script.Script) *transaction.Transaction {
	tx := transaction.NewTransaction()
	tx.Outputs = append(tx.Outputs, nil)
	tx.Outputs = append(tx.Outputs, &transaction.TransactionOutput{Satoshis: uint64(len(data))})
	tx.Outputs = append(tx.Outputs, &transaction.TransactionOutput{Satoshis: uint64(len(data)), LockingScript: locking})
	return tx
}

func fixedEngineError(err error) bool {
	return errors.Is(err, errCanceled) || errors.Is(err, errNilContext) || errors.Is(err, errNilDeclaration) ||
		errors.Is(err, errNilTransaction) || errors.Is(err, errNilBEEF) || errors.Is(err, errNilTxID) ||
		errors.Is(err, errTxNotFound) || errors.Is(err, errPanic) || errors.Is(err, errCryptoLimit)
}

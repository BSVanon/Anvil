package topics_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

var migrationAdmissionCaptureNames = map[string]map[string]string{
	"offer": {"maker": "maker", "refundHeight": "refund_height", "offerVout": "offer_vout"},
	"listing": {
		"protocol": "protocol", "tokenId": "token_id", "tick": "tick", "amount": "amount_text",
		"priceSats": "price_sats", "payAddress": "pay_pkh", "cancelPkhHex": "cancel_pkh",
	},
	"vault": {
		"vaultSats": "vault_sats", "protocol": "protocol", "tokenId": "token_id", "tick": "tick",
		"requestedAmount": "requested_amount", "priceSats": "price_sats", "cancelPkhHex": "cancel_hex",
		"buyerPubKeyHex": "buyer_key_hex", "expectedOutput0Hex": "expected_output_hex",
	},
}

func FuzzMigrationAdmissionDifferential(f *testing.F) {
	files := loadDifferentialFiles(f)
	names := []string{"offer", "listing", "vault"}
	declarations := make(map[string]*declared.Declaration, len(names))
	for pairIndex, name := range names {
		data, err := migration.FS.ReadFile(map[string]string{
			"offer": "tm_dex_swap.json", "listing": "tm_ordlock_listings.json", "vault": "tm_ordlock_buy_vaults.json",
		}[name])
		if err != nil {
			f.Fatal(err)
		}
		declarations[name], err = declared.Parse(data)
		if err != nil {
			f.Fatal(err)
		}
		for caseIndex := range parityAdmissionCases(files[name]) {
			f.Add(uint8(pairIndex), uint16(caseIndex))
		}
	}
	f.Fuzz(func(t *testing.T, pairByte uint8, caseByte uint16) {
		name := names[int(pairByte)%len(names)]
		cases := parityAdmissionCases(files[name])
		base := cases[int(caseByte)%len(cases)]
		declaredAnswer := migrationDeclaredAdmission(t, admission.NewTopicManager(declarations[name]), migrationAdmissionCaptureNames[name], files[name].AdmissionFields, base.Outputs)
		if !differential.Equal(base.Compiled, differential.Marshal(declaredAnswer)) {
			t.Fatalf("pair=%s recorded=%s declared=%s", name, base.Compiled, differential.Marshal(declaredAnswer))
		}
	})
}

func loadDifferentialFiles(t testing.TB) map[string]*differential.File {
	t.Helper()
	files, err := differential.Load(filepath.Join("..", "declared", "testdata", "differential"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func differentialTx(outputs []differential.Output) []byte {
	tx := transaction.NewTransaction()
	for _, output := range outputs {
		locking := script.Script(output.Script)
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: output.Satoshis, LockingScript: &locking})
	}
	return tx.Bytes()
}

func parityAdmissionCases(file *differential.File) []differential.Case {
	result := make([]differential.Case, 0)
	for _, test := range file.Cases {
		if test.Kind == differential.KindAdmission && test.Unrunnable == nil && differential.Equal(test.Compiled, test.Declared) && len(test.Outputs) != 0 {
			result = append(result, test)
		}
	}
	return result
}

func migrationDeclaredAdmission(t testing.TB, manager *admission.TopicManager, names map[string]string, fields []string, outputs []differential.Output) map[string]any {
	t.Helper()
	tx, err := transaction.NewTransactionFromBytes(differentialTx(outputs))
	if err != nil {
		t.Fatal(err)
	}
	admitted := make([]int, 0)
	projected := make(map[string]map[string]any)
	for vout := range tx.Outputs {
		captures, ok, err := manager.Extract(context.Background(), tx, uint32(vout))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		admitted = append(admitted, vout)
		object := make(map[string]any)
		for _, field := range fields {
			if value, present := captures.Get(names[field]); present {
				object[field] = migrationCaptureJSON(t, value)
			}
		}
		projected[strconv.Itoa(vout)] = object
	}
	return differential.AdmissionAnswer(admitted, projected)
}

func migrationCaptureJSON(t testing.TB, value declared.ConvertedValue) any {
	t.Helper()
	switch value.Type {
	case "utf8", "hex", "base58", "p2pkh_address", "uint_text":
		return value.Text
	case "uint", "uint_le", "uint_be", "decimal_uint":
		return *value.Uint
	case "int", "int_le", "int_be", "decimal_int":
		return *value.Int
	case "bool":
		return *value.Bool
	case "json_any", "typed_record":
		var result any
		if err := json.Unmarshal(value.JSON, &result); err != nil {
			t.Fatal(err)
		}
		return result
	default:
		t.Fatalf("unsupported capture type %q", value.Type)
		return nil
	}
}

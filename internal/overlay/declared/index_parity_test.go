package declared_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/differential"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type compiledAdmitter interface {
	OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error
}

func TestCompiledTopicKeyParity(t *testing.T) {
	files, err := differential.Load("testdata/differential")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("offer", func(t *testing.T) {
		record := firstRecord(t, files["offer"])
		if len(record.Outputs) < 2 {
			t.Fatal("offer fixture has no metadata output")
		}
		entry := topics.ParseDEXSwapMetadata(record.Outputs[1].Script)
		if entry == nil {
			t.Fatal("compiled offer parser refused fixture")
		}
		stored, key, primary := admitCompiledRecord(t, record, topics.DEXSwapTopicName,
			func(db *leveldb.DB) compiledAdmitter { return lookups.NewDEXSwapLookupService(db) })
		assertStoredTextPayload(t, stored, "maker", entry.Maker, false)
		assertStoredIntegerPayload(t, stored, "refundHeight", int64(entry.RefundHeight))
		assertStoredJSONPayload(t, stored, "offering", entry.Offering)
		assertStoredJSONPayload(t, stored, "requesting", entry.Requesting)
		assertStoredPrimarySuffix(t, key, primary)
	})

	t.Run("listing", func(t *testing.T) {
		record := firstRecord(t, files["listing"])
		entry := topics.ParseOrdLockScript(record.Outputs[record.Vout].Script)
		if entry == nil {
			t.Fatal("compiled listing parser refused fixture")
		}
		stored, key, primary := admitCompiledRecord(t, record, topics.OrdLockTopicName,
			func(db *leveldb.DB) compiledAdmitter { return lookups.NewOrdLockLookupService(db) })
		for _, expected := range []struct {
			field, value string
			omitEmpty    bool
		}{
			{"protocol", entry.Protocol, false}, {"tokenId", entry.TokenId, true},
			{"tick", entry.Tick, true}, {"amount", entry.Amount, false},
			{"payAddress", entry.PayAddress, false}, {"cancelPkhHex", entry.CancelPkhHex, false},
		} {
			assertStoredTextPayload(t, stored, expected.field, expected.value, expected.omitEmpty)
		}
		assertStoredIntegerPayload(t, stored, "priceSats", entry.PriceSats)
		assertStoredPrimarySuffix(t, key, primary)
	})

	t.Run("vault", func(t *testing.T) {
		record := firstRecord(t, files["vault"])
		entry := topics.ParseOrdLockBuyScript(record.Outputs[record.Vout].Script)
		if entry == nil {
			t.Fatal("compiled vault parser refused fixture")
		}
		stored, key, primary := admitCompiledRecord(t, record, topics.OrdLockBuyTopicName,
			func(db *leveldb.DB) compiledAdmitter { return lookups.NewOrdLockBuyLookupService(db) })
		for _, expected := range []struct {
			field, value string
			omitEmpty    bool
		}{
			{"protocol", entry.Protocol, true}, {"tokenId", entry.TokenId, true},
			{"tick", entry.Tick, true}, {"requestedAmount", entry.RequestedAmount, true},
			{"cancelPkhHex", entry.CancelPkhHex, false}, {"buyerPubKeyHex", entry.BuyerPubKeyHex, false},
			{"expectedOutput0Hex", entry.ExpectedOutput0Hex, false},
		} {
			assertStoredTextPayload(t, stored, expected.field, expected.value, expected.omitEmpty)
		}
		assertStoredIntegerPayload(t, stored, "vaultSats", entry.VaultSats)
		assertStoredIntegerPayload(t, stored, "priceSats", entry.PriceSats)
		assertStoredPrimarySuffix(t, key, primary)
	})
}

func admitCompiledRecord(t *testing.T, record differential.Record, topic string, newService func(*leveldb.DB) compiledAdmitter) (map[string]json.RawMessage, []byte, []byte) {
	t.Helper()
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tx := transaction.NewTransaction()
	for _, output := range record.Outputs {
		lockingScript := script.Script(bytes.Clone(output.Script))
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: &lockingScript, Satoshis: output.Satoshis})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	payload := &engine.OutputAdmittedByTopic{Topic: topic, OutputIndex: record.Vout, AtomicBEEF: atomic}
	if err := newService(db).OutputAdmittedByTopic(context.Background(), payload); err != nil {
		t.Fatalf("compiled admission: %v", err)
	}

	iterator := db.NewIterator(nil, nil)
	defer iterator.Release()
	if !iterator.Next() {
		t.Fatalf("compiled admission stored no record: %v", iterator.Error())
	}
	key := bytes.Clone(iterator.Key())
	body := bytes.Clone(iterator.Value())
	if iterator.Next() {
		t.Fatal("compiled admission stored more than one record")
	}
	if err := iterator.Error(); err != nil {
		t.Fatal(err)
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(body, &stored); err != nil {
		t.Fatalf("stored record JSON: %v", err)
	}
	return stored, key, declared.PrimaryKey(*tx.TxID(), record.Vout)
}

func firstRecord(t *testing.T, file *differential.File) differential.Record {
	t.Helper()
	if file == nil || len(file.Records) == 0 {
		t.Fatal("differential fixture has no records")
	}
	return file.Records[0]
}

func assertStoredTextPayload(t *testing.T, stored map[string]json.RawMessage, field, value string, omitEmpty bool) {
	t.Helper()
	raw, exists := stored[field]
	if omitEmpty && value == "" {
		if exists {
			t.Fatalf("stored %s=%s, want absent", field, raw)
		}
		return
	}
	if !exists {
		t.Fatalf("stored %s is absent", field)
	}
	var actual string
	if err := json.Unmarshal(raw, &actual); err != nil {
		t.Fatalf("stored %s: %v", field, err)
	}
	assertStoredKeyPayload(t, field, []byte(actual), declared.ConvertedValue{Type: "utf8", Text: value})
}

func assertStoredIntegerPayload(t *testing.T, stored map[string]json.RawMessage, field string, value int64) {
	t.Helper()
	assertStoredKeyPayload(t, field, stored[field], declared.ConvertedValue{Type: "int", Int: &value})
}

func assertStoredJSONPayload(t *testing.T, stored map[string]json.RawMessage, field string, value json.RawMessage) {
	t.Helper()
	converted, err := declared.ConvertCaptureValue(declared.Capture{Type: "json_any"}, declared.MemberMatchExact, value)
	if err != nil {
		t.Fatal(err)
	}
	assertStoredKeyPayload(t, field, stored[field], converted)
}

func assertStoredKeyPayload(t *testing.T, field string, stored []byte, value declared.ConvertedValue) {
	t.Helper()
	key, err := declared.ValueKey(value, "exact", "none")
	if err != nil {
		t.Fatal(err)
	}
	if len(key) < 2 || !bytes.Equal(stored, key[2:]) {
		t.Fatalf("stored %s=%q, declared K payload=%q", field, stored, key[2:])
	}
}

func assertStoredPrimarySuffix(t *testing.T, stored, primary []byte) {
	t.Helper()
	if !bytes.HasSuffix(stored, primary) {
		t.Fatalf("stored key %q does not end in primary key %q", stored, primary)
	}
}

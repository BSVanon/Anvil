package v3engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	finalCapTopicA   = "tm_cap_a"
	finalCapServiceA = "ls_cap_a"
	finalCapTopicB   = "tm_cap_b"
	finalCapServiceB = "ls_cap_b"
)

func TestFinalBEEFCapChecksStoredAncestorMergedByLaterTopic(t *testing.T) {
	parent := overlaytest.SpendingTx(t, &transaction.TransactionOutput{
		LockingScript: ptrScript(script.Script{script.OpTRUE}), Satoshis: 2,
	})
	offer := transaction.NewTransaction()
	offer.AddInputFromTx(parent, 0, nil)
	offer.Inputs[0].UnlockingScript = &script.Script{}
	for _, output := range finalCapOutputs(0) {
		offer.AddOutput(output)
	}
	storedOffer, err := transaction.NewBeefFromTransaction(offer)
	if err != nil {
		t.Fatal(err)
	}
	provenOffer := offer.Clone()
	mined := true
	provenOffer.MerklePath = transaction.NewMerklePath(overlaytest.FundingHeight+1, [][]*transaction.PathElement{
		{{Offset: 0, Hash: provenOffer.TxID(), Txid: &mined}},
	})
	spend := transaction.NewTransaction()
	spend.AddInputFromTx(provenOffer, 0, nil)
	spend.Inputs[0].UnlockingScript = &script.Script{}
	for _, output := range finalCapOutputs(1400) {
		spend.AddOutput(output)
	}
	spendRaw := encodeFixtureBEEF(t, spend, true)
	base := parseFinalCapBEEF(t, spendRaw)
	baseSize := finalCapStoredSize(t, base)

	final := base.Clone()
	if err := final.MergeBeef(storedOffer); err != nil {
		t.Fatal(err)
	}
	if finalSize := finalCapStoredSize(t, final); finalSize <= baseSize {
		t.Fatalf("stored ancestor did not grow charged BEEF: before=%d after=%d", baseSize, finalSize)
	}

	eng, store := newFinalCapEngine(t, baseSize, true, provenOffer)
	if err := store.InsertOutputs(t.Context(), finalCapTopicB, offer.TxID(), []uint32{0}, nil, storedOffer, nil); err != nil {
		t.Fatalf("seed B output: %v", err)
	}
	_, err = Submit(t.Context(), eng, overlay.TaggedBEEF{
		Beef: spendRaw, Topics: []string{finalCapTopicA, finalCapTopicB},
	}, engine.SubmitModeHistorical, nil)
	if !errors.Is(err, ErrTopicTxBEEFTooLarge) {
		t.Fatalf("submit error = %v, want %v", err, ErrTopicTxBEEFTooLarge)
	}
	for _, topic := range []string{finalCapTopicA, finalCapTopicB} {
		outpoint := &transaction.Outpoint{Txid: *spend.TxID(), Index: 0}
		if output, findErr := store.FindOutput(t.Context(), outpoint, &topic, nil, false); !errors.Is(findErr, engine.ErrNotFound) {
			t.Errorf("new output stored for %s: output=%+v err=%v", topic, output, findErr)
		}
		applied, appliedErr := store.DoesAppliedTransactionExist(t.Context(), &overlay.AppliedTransaction{Txid: spend.TxID(), Topic: topic})
		if appliedErr != nil || applied {
			t.Errorf("submit recorded as applied for %s: applied=%v err=%v", topic, applied, appliedErr)
		}
	}
	seed := &transaction.Outpoint{Txid: *offer.TxID(), Index: 0}
	if output, findErr := store.FindOutput(t.Context(), seed, ptrString(finalCapTopicB), nil, false); findErr != nil || output == nil || !output.Spent {
		t.Errorf("existing B input after refusal = %+v, %v; want retained and marked spent", output, findErr)
	}
}

func TestFinalBEEFCapAdmitsEqualityAndRefusesOneByteOver(t *testing.T) {
	_, equalRaw := finalCapTransaction(t, 1400)
	overTx, overRaw := finalCapTransaction(t, 1401)
	equalSize := finalCapStoredSize(t, parseFinalCapBEEF(t, equalRaw))
	overSize := finalCapStoredSize(t, parseFinalCapBEEF(t, overRaw))
	if overSize != equalSize+1 {
		t.Fatalf("fixture size delta = %d, want 1 (equal=%d over=%d)", overSize-equalSize, equalSize, overSize)
	}

	eng, store := newFinalCapEngine(t, equalSize, false, nil)
	if _, err := Submit(t.Context(), eng, overlay.TaggedBEEF{
		Beef: equalRaw, Topics: []string{finalCapTopicA},
	}, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatalf("equal submit: %v", err)
	}
	size, ok, err := store.TopicStoredSize(finalCapTopicA)
	if err != nil || !ok || size.Bytes != equalSize {
		t.Fatalf("charged bytes = %+v, counted=%v err=%v, want %d", size, ok, err, equalSize)
	}
	if _, err := Submit(t.Context(), eng, overlay.TaggedBEEF{
		Beef: overRaw, Topics: []string{finalCapTopicA},
	}, engine.SubmitModeHistorical, nil); !errors.Is(err, ErrTopicTxBEEFTooLarge) {
		t.Fatalf("one-byte-over submit error = %v, want %v", err, ErrTopicTxBEEFTooLarge)
	}
	overpoint := &transaction.Outpoint{Txid: *overTx.TxID(), Index: 0}
	topic := finalCapTopicA
	if output, err := store.FindOutput(t.Context(), overpoint, &topic, nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("one-byte-over output stored: output=%+v err=%v", output, err)
	}
}

func newFinalCapEngine(t *testing.T, maximum uint64, withB bool, proven *transaction.Transaction) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	root := t.TempDir()
	open := func(name string) *leveldb.DB {
		db, err := leveldb.OpenFile(filepath.Join(root, name), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	storageDB, lookupDB := open("storage"), open("lookup")
	dir := filepath.Join(root, "topics")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	write := func(topic, service string, maximum *uint64) {
		body := strings.ReplaceAll(commitDeclaredJSON, commitDeclaredTopic, topic)
		body = strings.ReplaceAll(body, commitDeclaredService, service)
		if maximum != nil {
			body = strings.Replace(body, `"scan":"all_outputs"`, fmt.Sprintf(`"scan":"all_outputs","max_tx_beef_bytes":%d`, *maximum), 1)
		}
		if err := os.WriteFile(filepath.Join(dir, topic+".json"), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write(finalCapTopicA, finalCapServiceA, &maximum)
	if withB {
		write(finalCapTopicB, finalCapServiceB, nil)
	}
	hdr, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hdr.Close() })
	overlaytest.SeedFundingBlock(t, hdr)
	if proven != nil {
		previous, err := hdr.HashAtHeight(overlaytest.FundingHeight)
		if err != nil {
			t.Fatal(err)
		}
		root := p2pchainhash.Hash(*proven.TxID())
		if err := hdr.AddHeaders(overlaytest.FundingHeight+1, []*wire.BlockHeader{
			wire.NewBlockHeader(1, previous, &root, 0x1d00ffff, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	store := anvilstorage.New(storageDB)
	eng, err := New(&Config{Storage: store, HeadersStore: hdr, LookupDB: lookupDB, HostingURL: "https://anvil.test", DeclaredDir: dir, BuiltinTopics: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	return eng, store
}

func finalCapTransaction(t *testing.T, padding int) (*transaction.Transaction, []byte) {
	t.Helper()
	tx := overlaytest.SpendingTx(t, finalCapOutputs(padding)...)
	return tx, encodeFixtureBEEF(t, tx, true)
}

func finalCapOutputs(padding int) []*transaction.TransactionOutput {
	match := script.Script{script.OpTRUE}
	outputs := []*transaction.TransactionOutput{{LockingScript: &match, Satoshis: 1}}
	if padding != 0 {
		pad := script.Script(append([]byte{script.OpFALSE, script.OpRETURN}, make([]byte, padding)...))
		outputs = append(outputs, &transaction.TransactionOutput{LockingScript: &pad})
	}
	return outputs
}

func parseFinalCapBEEF(t *testing.T, raw []byte) *transaction.Beef {
	t.Helper()
	beef, _, _, err := transaction.ParseBeef(raw)
	if err != nil {
		t.Fatal(err)
	}
	return beef
}

func finalCapStoredSize(t *testing.T, beef *transaction.Beef) uint64 {
	t.Helper()
	stored, err := anvilstorage.StorableBEEFBytes(beef, nil)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(len(stored))
}

func ptrString(value string) *string { return &value }

func ptrScript(value script.Script) *script.Script { return &value }

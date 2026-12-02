package topics_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"github.com/BSVanon/Anvil/internal/overlay/declared/migration"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type liveListingCorpus struct {
	Items []struct {
		Txid     string `json:"txid"`
		RawTxHex string `json:"raw_tx_hex"`
	} `json:"items"`
}

type liveOfferCorpus struct {
	Items []struct {
		BEEF string `json:"beef"`
	} `json:"items"`
}

func TestMigrationDeclarationsMatchLiveCorpusAdmission(t *testing.T) {
	t.Run("listings", func(t *testing.T) {
		var corpus liveListingCorpus
		loadLiveCorpus(t, "ordlock_listings.json", &corpus)
		compiled := topics.NewOrdLockTopicManager()
		declaration := liveDeclaration(t, "tm_ordlock_listings.json")
		if declaration.Admission.SpentInputs != "remove" {
			t.Fatal("listing declaration does not remove spent inputs")
		}
		declaredManager := admission.NewTopicManager(declaration)
		admitted := 0
		for _, item := range corpus.Items {
			raw := decodeLiveHex(t, item.RawTxHex)
			tx, err := transaction.NewTransactionFromBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			if tx.TxID().String() != item.Txid {
				t.Fatalf("txid=%s, want %s", tx.TxID(), item.Txid)
			}
			want := compiledAdmission(t, compiled, raw)
			got := declaredAdmission(t, declaredManager, tx)
			if !slices.Equal(got, want) {
				t.Fatalf("%s declared=%v compiled=%v", item.Txid, got, want)
			}
			admitted += len(got)
		}
		if len(corpus.Items) != 22 || admitted != 95 {
			t.Fatalf("transactions=%d admitted=%d, want 22 and 95", len(corpus.Items), admitted)
		}
	})

	t.Run("offers", func(t *testing.T) {
		var corpus liveOfferCorpus
		loadLiveCorpus(t, "dex_swap.json", &corpus)
		compiled := topics.NewDEXSwapTopicManager()
		declaration := liveDeclaration(t, "tm_dex_swap.json")
		if declaration.Admission.SpentInputs != "remove" {
			t.Fatal("offer declaration does not remove spent inputs")
		}
		declaredManager := admission.NewTopicManager(declaration)
		for _, item := range corpus.Items {
			blob, err := base64.StdEncoding.DecodeString(item.BEEF)
			if err != nil {
				t.Fatal(err)
			}
			beef, txid, err := transaction.NewBeefFromAtomicBytes(blob)
			if err != nil {
				t.Fatal(err)
			}
			tx := beef.FindTransactionByHash(txid)
			if tx == nil {
				t.Fatal("atomic BEEF has no focus transaction")
			}
			want := compiledAdmission(t, compiled, tx.Bytes())
			got := declaredAdmission(t, declaredManager, tx)
			if !slices.Equal(got, want) {
				t.Fatalf("declared=%v compiled=%v", got, want)
			}
		}
		if len(corpus.Items) != 1 {
			t.Fatalf("offers=%d, want 1", len(corpus.Items))
		}
	})
}

func loadLiveCorpus(t testing.TB, name string, target any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "declared", "testdata", "live", name))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(target); err != nil {
		t.Fatal(err)
	}
}

func liveDeclaration(t testing.TB, name string) *declared.Declaration {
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

func decodeLiveHex(t testing.TB, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func compiledAdmission(t testing.TB, manager compiledAdmitter, raw []byte) []int {
	t.Helper()
	instructions, err := manager.Admit(raw, []overlay.AdmittedOutput{{}, {}})
	if err != nil {
		t.Fatal(err)
	}
	if instructions == nil {
		return nil
	}
	if len(instructions.CoinsRemoved) != 2 || len(instructions.CoinsToRetain) != 0 {
		t.Fatalf("compiled spend policy=%+v", instructions)
	}
	return instructions.OutputsToAdmit
}

func declaredAdmission(t testing.TB, manager *admission.TopicManager, tx *transaction.Transaction) []int {
	t.Helper()
	var got []int
	for vout := range tx.Outputs {
		_, ok, err := manager.Extract(context.Background(), tx, uint32(vout))
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			got = append(got, vout)
		}
	}
	return got
}

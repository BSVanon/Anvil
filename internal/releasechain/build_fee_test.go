package releasechain

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const testDiscoveryAddress = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"

func TestFanoutFeeBoundariesAreExact(t *testing.T) {
	dir := t.TempDir()
	compressedPath := filepath.Join(dir, "binary.zst")
	if err := os.WriteFile(compressedPath, []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	plain := sha256.Sum256([]byte("binary"))
	compressed := sha256.Sum256([]byte{1})
	plainHex, compressedHex := hex.EncodeToString(plain[:]), hex.EncodeToString(compressed[:])
	prepared := PreparedBinary{ManifestBinary: ManifestBinary{Name: "anvil-linux-amd64", Size: 1, SHA256: plainHex, Compression: "zstd", CompressedSize: 1, CompressedSHA256: compressedHex, Parts: make([]string, 1)}, CompressedPath: compressedPath}
	base := Manifest{Format: ManifestFormat, Version: ManifestVersion, Tag: "v3.7.0", Checksums: []byte(plainHex + "  anvil-linux-amd64\n"), Signature: []byte("x")}
	key, _ := ec.NewPrivateKey()
	_, lock, err := FundingAddress(key)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanPrepared(base, []PreparedBinary{prepared}, 1, lock, testDiscoveryAddress, 1000)
	if err != nil {
		t.Fatal(err)
	}
	withChange, err := BuildRelease(fundingTransaction(lock, plan.Required+1000), key, "", testDiscoveryAddress, 1000, base, []PreparedBinary{prepared}, 1)
	if err != nil {
		t.Fatal(err)
	}
	delta := withChange.Transactions[0].Fee - plan.FanoutFee
	for _, test := range []struct {
		name       string
		surplus    uint64
		wantChange uint64
	}{
		{"zero-surplus", 0, 0},
		{"one-satoshi", 1, 0},
		{"change-fee-gap", delta, 0},
		{"first-change", delta + 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			built, err := BuildRelease(fundingTransaction(lock, plan.Required+test.surplus), key, "", testDiscoveryAddress, 1000, base, []PreparedBinary{prepared}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if built.Change != test.wantChange {
				t.Fatalf("change=%d want %d", built.Change, test.wantChange)
			}
			var actual uint64
			for i, signed := range built.Transactions {
				ef, decodeErr := hex.DecodeString(signed.EFHex)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				tx, parseErr := transaction.NewTransactionFromBytes(ef)
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				var sources, outputs uint64
				for _, input := range tx.Inputs {
					if input.SourceTxOutput() == nil {
						t.Fatal("EF has no source output")
					}
					sources += input.SourceTxOutput().Satoshis
				}
				for _, output := range tx.Outputs {
					outputs += output.Satoshis
				}
				fee := sources - outputs
				if fee != signed.Fee {
					t.Fatalf("transaction %d fee=%d recorded=%d", i, fee, signed.Fee)
				}
				actual += fee
			}
			if actual != built.TotalFee {
				t.Fatalf("actual total=%d reported=%d", actual, built.TotalFee)
			}
		})
	}
}

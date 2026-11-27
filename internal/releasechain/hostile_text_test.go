package releasechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestManifestFilenameErrorIsBounded(t *testing.T) {
	digest := sha256.Sum256([]byte("x"))
	hash := hex.EncodeToString(digest[:])
	manifest := Manifest{Format: ManifestFormat, Version: ManifestVersion, Tag: "v3.7.0", Checksums: []byte(hash + "  victim\n"), Signature: []byte("x"), Binaries: []ManifestBinary{{Name: "victim", Size: 1, SHA256: hash, Compression: "zstd", CompressedSize: 1, CompressedSHA256: hash, Parts: []string{strings.Repeat("a", 64)}}}}
	data, err := EncodeManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	locking := &script.Script{}
	_ = locking.AppendOpcodes(script.OpFALSE, script.OpRETURN)
	for _, field := range [][]byte{[]byte(BPrefix), data, []byte(ManifestMediaType), []byte(ManifestEncoding), []byte(strings.Repeat("X", 1<<20))} {
		if err := locking.AppendPushData(field); err != nil {
			t.Fatal(err)
		}
	}
	tx := transaction.NewTransaction()
	source := chainhash.DoubleHashH([]byte("hostile filename"))
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &source, UnlockingScript: &empty, SequenceNumber: transaction.DefaultSequenceNumber})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	fetcher := memoryFetcher{tx.TxID().String(): tx.Bytes()}
	_, err = FetchManifest(context.Background(), fetcher, tx.TxID().String())
	if err == nil {
		t.Fatal("expected filename refusal")
	}
	if len(err.Error()) >= 4096 {
		t.Fatalf("hostile filename produced %d-byte error", len(err.Error()))
	}
}

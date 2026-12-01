package releasechain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/release"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/klauspost/compress/zstd"
)

type memoryFetcher map[string][]byte

func (f memoryFetcher) FetchRawTx(_ context.Context, txid string) ([]byte, string, error) {
	raw, ok := f[txid]
	if !ok {
		return nil, "", fmt.Errorf("missing %s", txid)
	}
	return append([]byte(nil), raw...), "memory", nil
}

func TestPublishVerifyRoundTripAndFees(t *testing.T) {
	dir := t.TempDir()
	binary := make([]byte, 2000)
	var seed uint32 = 1
	for i := range binary {
		seed = seed*1664525 + 1013904223
		binary[i] = byte(seed >> 24)
	}
	name := "anvil-linux-amd64"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, binary, 0755); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(binary)
	hash := hex.EncodeToString(digest[:])
	checksums := []byte(hash + "  " + name + "\n")
	releaseKey, _ := ec.NewPrivateKey()
	sig, err := release.Sign("v3.7.0", checksums, releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareBinary(path, filepath.Join(dir, "work"), name, hash, 80)
	if err != nil {
		t.Fatal(err)
	}
	beforeReuse, err := os.Stat(prepared.CompressedPath)
	if err != nil {
		t.Fatal(err)
	}
	preparedAgain, err := PrepareBinary(path, filepath.Join(dir, "work"), name, hash, 80)
	if err != nil {
		t.Fatal(err)
	}
	afterReuse, err := os.Stat(preparedAgain.CompressedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeReuse, afterReuse) {
		t.Fatal("publish preparation rebuilt instead of reusing compressed bytes")
	}
	base := Manifest{Format: ManifestFormat, Version: ManifestVersion, Tag: "v3.7.0", Checksums: checksums, Signature: release.FormatSigFile(sig)}
	fundingKey, _ := ec.NewPrivateKey()
	_, lock, err := FundingAddress(fundingKey)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanPrepared(base, []PreparedBinary{prepared}, 80, lock, testDiscoveryAddress, 1000)
	if err != nil {
		t.Fatal(err)
	}
	funding := fundingTransaction(lock, plan.Required+500)
	built, err := BuildRelease(funding, fundingKey, "", testDiscoveryAddress, 1000, base, []PreparedBinary{prepared}, 80)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Transactions) < 4 {
		t.Fatalf("transactions=%d, want several parts", len(built.Transactions))
	}
	fetcher := memoryFetcher{}
	for _, item := range built.Transactions {
		raw, decodeErr := hex.DecodeString(item.RawHex)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		fetcher[item.Txid] = raw
		if item.Fee < uint64(len(raw)) {
			t.Fatalf("%s fee %d < size %d at 1000 sat/kB", item.Name, item.Fee, len(raw))
		}
	}
	manifest, err := FetchManifest(context.Background(), fetcher, built.ManifestTxid)
	if err != nil {
		t.Fatal(err)
	}
	parsedSig, err := release.ParseSigFile(manifest.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := release.VerifyWithKeys(manifest.Tag, manifest.Checksums, parsedSig, []*ec.PublicKey{releaseKey.PubKey()}); err != nil {
		t.Fatal(err)
	}
	verified, err := VerifyBinaryParts(context.Background(), fetcher, manifest.Binaries[0], dir)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Cleanup()
	got, err := os.ReadFile(verified.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, binary) {
		t.Fatal("verified binary differs")
	}
	fanoutRaw, _ := hex.DecodeString(built.Transactions[0].RawHex)
	fanout, err := transaction.NewTransactionFromBytes(fanoutRaw)
	if err != nil {
		t.Fatal(err)
	}
	for i, child := range built.Transactions[1:] {
		want := child.Fee
		if child.Kind == "manifest" {
			want += DiscoveryMarkerSatoshis
		}
		if fanout.Outputs[i].Satoshis != want {
			t.Fatalf("fanout output %d=%d, want child funding %d", i, fanout.Outputs[i].Satoshis, want)
		}
	}
	wantChange := plan.Required + 500 - built.TotalFee - DiscoveryMarkerSatoshis
	if built.Change != wantChange {
		t.Fatalf("change=%d, want %d", built.Change, wantChange)
	}
}

func TestVerificationTamperingAndBounds(t *testing.T) {
	plain := bytes.Repeat([]byte("A"), 4096)
	compressed := compressForTest(t, plain)
	part := partTransaction(t, "bomb.zst.001", compressed)
	txid := part.TxID().String()
	fetcher := memoryFetcher{txid: part.Bytes()}
	h := sha256.Sum256(compressed)
	binaryHash := sha256.Sum256(plain)
	binary := ManifestBinary{Name: "bomb", Size: 1, SHA256: hex.EncodeToString(binaryHash[:]), Compression: "zstd", CompressedSize: int64(len(compressed)), CompressedSHA256: hex.EncodeToString(h[:]), Parts: []string{txid}}
	if _, err := VerifyBinaryParts(context.Background(), fetcher, binary, t.TempDir()); err == nil || !strings.Contains(err.Error(), "decompressed size is 2; want 1") {
		t.Fatalf("bomb error=%v", err)
	}

	other := partTransaction(t, "bomb.zst.001", []byte("other compressed data"))
	binary.Parts = []string{other.TxID().String()}
	binary.CompressedSize = int64(len("other compressed data"))
	fetcher[other.TxID().String()] = other.Bytes()
	if _, err := VerifyBinaryParts(context.Background(), fetcher, binary, t.TempDir()); err == nil || !strings.Contains(err.Error(), "compressed SHA-256 mismatch") {
		t.Fatalf("tamper error=%v", err)
	}

	fetcher[txid] = other.Bytes()
	binary.Parts = []string{txid}
	binary.CompressedSize = int64(len(compressed))
	if _, err := VerifyBinaryParts(context.Background(), fetcher, binary, t.TempDir()); err == nil || !strings.Contains(err.Error(), "do not hash") {
		t.Fatalf("txid binding error=%v", err)
	}
}

func fundingTransaction(lock *script.Script, sats uint64) *transaction.Transaction {
	tx := transaction.NewTransaction()
	h := chainhash.DoubleHashH([]byte("funding source"))
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &h, SourceTxOutIndex: 0, UnlockingScript: &empty, SequenceNumber: transaction.DefaultSequenceNumber})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: lock})
	return tx
}
func partTransaction(t *testing.T, name string, data []byte) *transaction.Transaction {
	t.Helper()
	locking, err := EncodeB(BRecord{data, []byte(PartMediaType), []byte(PartEncoding), []byte(name)})
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	h := chainhash.DoubleHashH([]byte(name + string(data)))
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &h, UnlockingScript: &empty, SequenceNumber: transaction.DefaultSequenceNumber})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	return tx
}
func compressForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	enc, err := zstd.NewWriter(&out, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

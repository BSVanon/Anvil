package releasechain

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/release"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
)

func journalGraphFixture(t *testing.T) JournalGraph {
	t.Helper()
	dir := t.TempDir()
	data := make([]byte, 2000)
	var seed uint32 = 31
	for i := range data {
		seed = seed*1664525 + 1013904223
		data[i] = byte(seed >> 24)
	}
	name := "anvil-linux-amd64"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	hash := hex.EncodeToString(digest[:])
	checksums := []byte(hash + "  " + name + "\n")
	releaseKey, _ := ec.NewPrivateKey()
	sig, err := release.Sign("v3.7.0", checksums, releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareBinary(path, filepath.Join(dir, "prepared"), name, hash, 400)
	if err != nil {
		t.Fatal(err)
	}
	base := Manifest{Format: ManifestFormat, Version: ManifestVersion, Tag: "v3.7.0", Checksums: checksums, Signature: release.FormatSigFile(sig)}
	fundingKey, _ := ec.NewPrivateKey()
	address, lock, err := FundingAddress(fundingKey)
	if err != nil {
		t.Fatal(err)
	}
	funding := fundingTransaction(lock, 2_000_000)
	built, err := BuildRelease(funding, fundingKey, "", testDiscoveryAddress, 1000, base, []PreparedBinary{prepared}, 400)
	if err != nil {
		t.Fatal(err)
	}
	sidecars := filepath.Join(dir, "sidecars")
	if err := os.Mkdir(sidecars, 0700); err != nil {
		t.Fatal(err)
	}
	graph := JournalGraph{Tag: base.Tag, FundingTxid: funding.TxID().String(), ManifestTxid: built.ManifestTxid, ChangeAddress: address.AddressString, DiscoveryAddress: testDiscoveryAddress, FundingLock: lock, Funding: built.Funding, SidecarDir: sidecars, Verify: func(tag string, checksums, signature []byte) (*ec.PublicKey, error) {
		return release.VerifyWithKeys(tag, checksums, signature, []*ec.PublicKey{releaseKey.PubKey()})
	}}
	for _, signed := range built.Transactions {
		ef, decodeErr := hex.DecodeString(signed.EFHex)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if err := os.WriteFile(filepath.Join(sidecars, signed.Txid+".ef"), ef, 0600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(ef)
		graph.Transactions = append(graph.Transactions, JournalGraphTransaction{Kind: signed.Kind, Name: signed.Name, Txid: signed.Txid, Fee: signed.Fee, SidecarSHA256: hex.EncodeToString(sum[:]), SidecarSize: int64(len(ef))})
	}
	return graph
}

func TestValidatePublishJournalAcceptsBuiltGraph(t *testing.T) {
	graph := journalGraphFixture(t)
	if err := ValidatePublishJournal(graph); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePublishJournalRejectsInvalidInputScripts(t *testing.T) {
	base := journalGraphFixture(t)
	for index, entry := range base.Transactions {
		index, entry := index, entry
		t.Run(entry.Kind+"-"+entry.Name, func(t *testing.T) {
			graph := journalGraphFixture(t)
			changed := replaceJournalUnlockingScript(t, &graph, index)
			if changed.Kind == "part" {
				partIndex := index - 1
				rewriteGraphManifest(t, &graph, func(manifest *Manifest) {
					manifest.Binaries[0].Parts[partIndex] = changed.Txid
				})
			}
			err := ValidatePublishJournal(graph)
			if err == nil || !strings.Contains(err.Error(), "unlocking script is invalid") {
				t.Fatalf("invalid %s input script error=%v", changed.Kind, err)
			}
		})
	}
}

func TestValidatePublishJournalStructuralRefusals(t *testing.T) {
	t.Run("not-named-funding-transaction", func(t *testing.T) {
		graph := journalGraphFixture(t)
		graph.FundingTxid = strings.Repeat("a", 64)
		graph.Funding = append([]FundingOutpoint(nil), graph.Funding...)
		for i := range graph.Funding {
			graph.Funding[i].Txid = graph.FundingTxid
		}
		if err := ValidatePublishJournal(graph); err == nil || !strings.Contains(err.Error(), "named funding") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("manifest-for-another-tag", func(t *testing.T) {
		graph := journalGraphFixture(t)
		graph.Tag = "v3.7.1"
		if err := ValidatePublishJournal(graph); err == nil || !strings.Contains(err.Error(), "does not match command tag") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("part-list-mismatch", func(t *testing.T) {
		graph := journalGraphFixture(t)
		rewriteGraphManifest(t, &graph, func(manifest *Manifest) { manifest.Binaries[0].Parts[0] = strings.Repeat("e", 64) })
		if err := ValidatePublishJournal(graph); err == nil || !strings.Contains(err.Error(), "does not match the manifest") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("edited-ordering", func(t *testing.T) {
		graph := journalGraphFixture(t)
		graph.Transactions[1], graph.Transactions[2] = graph.Transactions[2], graph.Transactions[1]
		if err := ValidatePublishJournal(graph); err == nil || !strings.Contains(err.Error(), "does not match the manifest") {
			t.Fatalf("error=%v", err)
		}
	})
}

func TestJournalSidecarTxidBinding(t *testing.T) {
	graph := journalGraphFixture(t)
	entry := graph.Transactions[1]
	other := graph.Transactions[2]
	raw, err := os.ReadFile(filepath.Join(graph.SidecarDir, other.Txid+".ef"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(graph.SidecarDir, entry.Txid+".ef"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	entry.SidecarSHA256 = hex.EncodeToString(digest[:])
	entry.SidecarSize = int64(len(raw))
	if _, err := readJournalEF(graph.SidecarDir, entry); err == nil || !strings.Contains(err.Error(), "transaction id") {
		t.Fatalf("error=%v", err)
	}
}

func TestJournalChildSpendUniquenessAndFee(t *testing.T) {
	graph := journalGraphFixture(t)
	fanout, err := readJournalEF(graph.SidecarDir, graph.Transactions[0])
	if err != nil {
		t.Fatal(err)
	}
	entry := graph.Transactions[1]
	child, err := readJournalEF(graph.SidecarDir, entry)
	if err != nil {
		t.Fatal(err)
	}
	spent := make(map[uint32]bool)
	if _, err := validateChild(child, fanout, 0, entry, PartMediaType, PartEncoding, entry.Name, "", spent); err != nil {
		t.Fatal(err)
	}
	if _, err := validateChild(child, fanout, 0, entry, PartMediaType, PartEncoding, entry.Name, "", spent); err == nil || !strings.Contains(err.Error(), "spent twice") {
		t.Fatalf("duplicate spend error=%v", err)
	}
	if _, err := validateChild(child, fanout, 1, entry, PartMediaType, PartEncoding, entry.Name, "", make(map[uint32]bool)); err == nil || !strings.Contains(err.Error(), "own fan-out output") {
		t.Fatalf("wrong output error=%v", err)
	}
	entry.Fee++
	if err := validateActualFee(child, entry); err == nil || !strings.Contains(err.Error(), "fee does not match") {
		t.Fatalf("fee error=%v", err)
	}
}

func rewriteGraphManifest(t *testing.T, graph *JournalGraph, mutate func(*Manifest)) {
	t.Helper()
	index := len(graph.Transactions) - 1
	entry := graph.Transactions[index]
	tx, err := readJournalEF(graph.SidecarDir, entry)
	if err != nil {
		t.Fatal(err)
	}
	record, err := journalBRecord(tx, ManifestMediaType, ManifestEncoding, graph.DiscoveryAddress)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := DecodeManifest(record.Data)
	if err != nil {
		t.Fatal(err)
	}
	mutate(manifest)
	data, err := EncodeManifest(*manifest)
	if err != nil {
		t.Fatal(err)
	}
	locking, err := EncodeB(BRecord{Data: data, MediaType: []byte(ManifestMediaType), Encoding: []byte(ManifestEncoding), Filename: record.Filename})
	if err != nil {
		t.Fatal(err)
	}
	tx.Outputs[0].LockingScript = locking
	ef, err := tx.EF()
	if err != nil {
		t.Fatal(err)
	}
	entry.Txid = tx.TxID().String()
	digest := sha256.Sum256(ef)
	entry.SidecarSHA256 = hex.EncodeToString(digest[:])
	entry.SidecarSize = int64(len(ef))
	if err := os.WriteFile(filepath.Join(graph.SidecarDir, entry.Txid+".ef"), ef, 0600); err != nil {
		t.Fatal(err)
	}
	graph.Transactions[index] = entry
	graph.ManifestTxid = entry.Txid
}

func replaceJournalUnlockingScript(t *testing.T, graph *JournalGraph, index int) JournalGraphTransaction {
	t.Helper()
	entry := graph.Transactions[index]
	tx, err := readJournalEF(graph.SidecarDir, entry)
	if err != nil {
		t.Fatal(err)
	}
	invalid := script.Script{script.OpTRUE}
	tx.Inputs[0].UnlockingScript = &invalid
	ef, err := tx.EF()
	if err != nil {
		t.Fatal(err)
	}
	entry.Txid = tx.TxID().String()
	digest := sha256.Sum256(ef)
	entry.SidecarSHA256 = hex.EncodeToString(digest[:])
	entry.SidecarSize = int64(len(ef))
	if err := os.WriteFile(filepath.Join(graph.SidecarDir, entry.Txid+".ef"), ef, 0600); err != nil {
		t.Fatal(err)
	}
	graph.Transactions[index] = entry
	if entry.Kind == "manifest" {
		graph.ManifestTxid = entry.Txid
	}
	return entry
}

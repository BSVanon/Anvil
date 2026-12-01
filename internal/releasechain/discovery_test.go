package releasechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type fakeHistory struct {
	pages map[string]txsource.ConfirmedHistoryPage
	calls int
}

func (f *fakeHistory) ConfirmedHistory(_ context.Context, _ string, cursor string, _ int) (txsource.ConfirmedHistoryPage, error) {
	f.calls++
	page, ok := f.pages[cursor]
	if !ok {
		return txsource.ConfirmedHistoryPage{}, fmt.Errorf("unexpected cursor %q", cursor)
	}
	return page, nil
}

func discoveryVerifier(key *ec.PrivateKey) DiscoveryVerifier {
	return func(tag string, checksums, signature []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, signature, []*ec.PublicKey{key.PubKey()})
	}
}

func manifestData(t *testing.T, tag string, key *ec.PrivateKey, variant byte) []byte {
	t.Helper()
	plain := sha256.Sum256([]byte{variant})
	compressed := sha256.Sum256([]byte{variant, 1})
	plainHex := hex.EncodeToString(plain[:])
	checksums := []byte(plainHex + "  anvil-linux-amd64\n")
	signature, err := anvilrelease.Sign(tag, checksums, key)
	if err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		Format: ManifestFormat, Version: ManifestVersion, Tag: tag,
		Checksums: checksums, Signature: anvilrelease.FormatSigFile(signature),
		Binaries: []ManifestBinary{{Name: "anvil-linux-amd64", Size: 1, SHA256: plainHex, Compression: "zstd", CompressedSize: 1, CompressedSHA256: hex.EncodeToString(compressed[:]), Parts: []string{fmt.Sprintf("%064x", variant+1)}}},
	}
	raw, err := EncodeManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func manifestTransaction(t *testing.T, data []byte, nonce byte) (string, []byte) {
	t.Helper()
	locking, err := EncodeB(BRecord{Data: data, MediaType: []byte(ManifestMediaType), Encoding: []byte(ManifestEncoding), Filename: []byte("anvil-" + manifestTag(t, data) + "-manifest.json")})
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	source := chainhash.DoubleHashH([]byte{nonce})
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &source, UnlockingScript: &empty})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	return tx.TxID().String(), tx.Bytes()
}

func manifestTag(t *testing.T, data []byte) string {
	t.Helper()
	manifest, err := DecodeManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	return manifest.Tag
}

func historyEntry(txid string, height uint64) txsource.ConfirmedHistoryEntry {
	return txsource.ConfirmedHistoryEntry{Txid: txid, Height: height}
}

func TestDiscoveryCensorshipAndStatelessReorg(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	oldID, oldRaw := manifestTransaction(t, manifestData(t, "v3.8.1", key, 1), 1)
	newID, newRaw := manifestTransaction(t, manifestData(t, "v3.9.0", key, 2), 2)
	fetcher := memoryFetcher{oldID: oldRaw, newID: newRaw}
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(oldID, 100)}, Tip: 110}}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || result.Status != DiscoveryStatusSelected || result.Version != "v3.8.1" || result.ManifestTxid != oldID || result.EntryCount != 1 || result.OldestHeight != 100 || result.IndexerTip != 110 {
		t.Fatalf("censored scan result=%+v err=%v", result, err)
	}
	history.pages[""] = txsource.ConfirmedHistoryPage{Entries: []txsource.ConfirmedHistoryEntry{historyEntry(newID, 109), historyEntry(oldID, 100)}, Tip: 110}
	result, err = DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || result.Version != "v3.9.0" {
		t.Fatalf("first reorg scan result=%+v err=%v", result, err)
	}
	history.pages[""] = txsource.ConfirmedHistoryPage{Entries: []txsource.ConfirmedHistoryEntry{historyEntry(oldID, 100)}, Tip: 111}
	result, err = DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || result.Version != "v3.8.1" {
		t.Fatalf("second reorg scan retained state: result=%+v err=%v", result, err)
	}
}

func TestDiscoveryPagingReplayAndConflict(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	data := manifestData(t, "v3.9.0", key, 3)
	firstID, firstRaw := manifestTransaction(t, data, 3)
	replayID, replayRaw := manifestTransaction(t, data, 4)
	oldA, oldARaw := manifestTransaction(t, manifestData(t, "v3.8.9", key, 4), 5)
	oldB, oldBRaw := manifestTransaction(t, manifestData(t, "v3.8.9", key, 5), 6)
	fetcher := memoryFetcher{firstID: firstRaw, replayID: replayRaw, oldA: oldARaw, oldB: oldBRaw}
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{
		"":      {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(replayID, 120)}, NextCursor: "two", Tip: 125},
		"two":   {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(oldA, 110)}, NextCursor: "three"},
		"three": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(firstID, 100), historyEntry(oldB, 90)}},
	}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || history.calls != 3 || result.Status != DiscoveryStatusSelected || result.Version != "v3.9.0" || result.SkipCounts[SkipReplay] != 1 || result.SkipCounts[SkipConflict] != 1 || len(result.ConflictVersions) != 1 || result.ConflictVersions[0] != "v3.8.9" {
		t.Fatalf("paged result=%+v calls=%d err=%v", result, history.calls, err)
	}

	highConflictID, highConflictRaw := manifestTransaction(t, manifestData(t, "v3.9.0", key, 6), 7)
	fetcher[highConflictID] = highConflictRaw
	history = &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(firstID, 120), historyEntry(highConflictID, 121)}, Tip: 125}}}
	result, err = DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || result.Status != DiscoveryStatusConflict || result.ManifestTxid != "" || result.Version != "v3.9.0" {
		t.Fatalf("highest conflict result=%+v err=%v", result, err)
	}
}

func TestDiscoveryLivePagingShapeSelectsByVersion(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	token := strings.Repeat("ab", 226)
	versions := []string{"v3.8.1", "v3.8.2", "v3.9.0", "v3.8.3"}
	heights := []uint64{976492, 977935, 972073, 974195}
	fetcher := memoryFetcher{}
	entries := make([]txsource.ConfirmedHistoryEntry, len(versions))
	for index, version := range versions {
		txid, raw := manifestTransaction(t, manifestData(t, version, key, byte(index+20)), byte(index+30))
		fetcher[txid] = raw
		entries[index] = historyEntry(txid, heights[index])
	}
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{
		"":    {Entries: entries[:2], NextCursor: token, Tip: 980000},
		token: {Entries: entries[2:]},
	}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(key))
	if err != nil || history.calls != 2 || result.Status != DiscoveryStatusSelected || result.Version != "v3.9.0" || result.ManifestTxid != entries[2].Txid || result.OldestHeight != 972073 {
		t.Fatalf("result=%+v calls=%d err=%v", result, history.calls, err)
	}
}

func TestDiscoveryNeverDowngrades(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	for _, offered := range []string{"v3.8.9", "v3.9.0"} {
		t.Run(offered, func(t *testing.T) {
			txid, raw := manifestTransaction(t, manifestData(t, offered, key, 7), 8)
			history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(txid, 1)}, Tip: 2}}}
			result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.9.0", history, memoryFetcher{txid: raw}, discoveryVerifier(key))
			if err != nil || result.Status != DiscoveryStatusNoUpdate || result.Version != offered {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

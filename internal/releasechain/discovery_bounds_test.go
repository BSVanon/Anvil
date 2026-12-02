package releasechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type fullHistory struct{ calls int }

type boundedDiscoverySource struct {
	boundedLimit int64
	normalCalled bool
}

func (s *boundedDiscoverySource) FetchRawTx(context.Context, string) ([]byte, string, error) {
	s.normalCalled = true
	return nil, "", txsource.ErrMiss
}

func (s *boundedDiscoverySource) FetchRawTxBounded(_ context.Context, _ string, limit int64) ([]byte, string, error) {
	s.boundedLimit = limit
	return nil, "", txsource.ErrResponseTooLarge
}

func (f *fullHistory) ConfirmedHistory(_ context.Context, _ string, _ string, limit int) (txsource.ConfirmedHistoryPage, error) {
	f.calls++
	entries := make([]txsource.ConfirmedHistoryEntry, limit)
	for index := range entries {
		entries[index] = txsource.ConfirmedHistoryEntry{Txid: "invalid", Height: uint64(100_000 - index)}
	}
	return txsource.ConfirmedHistoryPage{Entries: entries, NextCursor: fmt.Sprintf("cursor-%d", f.calls), Tip: 100_001}, nil
}

func TestDiscoveryFixedBoundsCutScanHonestly(t *testing.T) {
	if DiscoveryMaxHistoryEntries < DiscoveryHistoryPageSize || DiscoveryMaxPages < 3 || DiscoveryMaxCandidates < 2 || DiscoveryMaxCandidateBytes <= MaxManifestData {
		t.Fatal("discovery bounds no longer cover the documented scan shape")
	}
	pages := make(map[string]txsource.ConfirmedHistoryPage)
	cursor := ""
	for page := 0; page < DiscoveryMaxPages; page++ {
		next := fmt.Sprintf("page-%d", page+1)
		pages[cursor] = txsource.ConfirmedHistoryPage{Entries: []txsource.ConfirmedHistoryEntry{{Txid: "invalid", Height: uint64(100 - page)}}, NextCursor: next, Tip: 100}
		cursor = next
	}
	history := &fakeHistory{pages: pages}
	key, _ := ec.NewPrivateKey()
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, memoryFetcher{}, discoveryVerifier(key))
	if err != nil || !result.Incomplete || result.IncompleteBound != DiscoveryPageBound || history.calls != DiscoveryMaxPages || result.EntryCount != DiscoveryMaxPages {
		t.Fatalf("bounded result=%+v calls=%d err=%v", result, history.calls, err)
	}
}

func TestDiscoveryHistoryEntryBound(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	history := &fullHistory{}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, memoryFetcher{}, discoveryVerifier(key))
	if err != nil || !result.Incomplete || result.IncompleteBound != DiscoveryEntryBound || result.EntryCount != DiscoveryMaxHistoryEntries || history.calls >= DiscoveryMaxPages {
		t.Fatalf("entry bound result=%+v calls=%d err=%v", result, history.calls, err)
	}
}

func TestDiscoveryUsesBoundedCandidateFetch(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	txid := fmt.Sprintf("%064x", 1)
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(txid, 1)}, Tip: 2}}}
	source := &boundedDiscoverySource{}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, source, discoveryVerifier(key))
	if err != nil || source.normalCalled || source.boundedLimit != DiscoveryMaxCandidateBytes || result.SkipCounts[SkipOversize] != 1 {
		t.Fatalf("result=%+v source=%+v err=%v", result, source, err)
	}
}

func TestDiscoveryEmptyHistoryStatus(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Tip: 2}}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, memoryFetcher{}, discoveryVerifier(key))
	if err != nil || result.Status != "none_found" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestDiscoverySkipReasonCodes(t *testing.T) {
	trusted, _ := ec.NewPrivateKey()
	wrong, _ := ec.NewPrivateKey()
	wrongID, wrongRaw := manifestTransaction(t, manifestData(t, "v3.9.0", wrong, 8), 10)

	badData := manifestData(t, "v3.9.1", trusted, 9)
	badManifest, err := DecodeManifest(badData)
	if err != nil {
		t.Fatal(err)
	}
	replacement := sha256.Sum256([]byte("changed after signing"))
	replacementHex := hex.EncodeToString(replacement[:])
	badManifest.Checksums = []byte(replacementHex + "  anvil-linux-amd64\n")
	badManifest.Binaries[0].SHA256 = replacementHex
	badData, err = EncodeManifest(*badManifest)
	if err != nil {
		t.Fatal(err)
	}
	badID, badRaw := manifestTransaction(t, badData, 11)

	truncatedID := fmt.Sprintf("%064x", 12)
	oversizeID := fmt.Sprintf("%064x", 13)
	nonManifest := transaction.NewTransaction()
	lock, _ := EncodeB(BRecord{Data: []byte("part"), MediaType: []byte(PartMediaType), Encoding: []byte(PartEncoding), Filename: []byte("part")})
	source := chainhash.DoubleHashH([]byte("not manifest"))
	empty := script.Script{}
	nonManifest.AddInput(&transaction.TransactionInput{SourceTXID: &source, UnlockingScript: &empty})
	nonManifest.AddOutput(&transaction.TransactionOutput{LockingScript: lock})
	nonManifestID := nonManifest.TxID().String()
	prereleaseID, prereleaseRaw := rawManifestLikeTransaction(t, `{"tag":"v3.9.2-rc.1"}`, "anvil-v3.9.2-rc.1-manifest.json", 30)
	buildID, buildRaw := rawManifestLikeTransaction(t, `{"tag":"v3.9.2+build.1"}`, "anvil-v3.9.2+build.1-manifest.json", 31)

	fetcher := memoryFetcher{
		wrongID: wrongRaw, badID: badRaw, truncatedID: {1, 2, 3},
		oversizeID: make([]byte, DiscoveryMaxCandidateBytes+1), nonManifestID: nonManifest.Bytes(),
		prereleaseID: prereleaseRaw, buildID: buildRaw,
	}
	entries := []txsource.ConfirmedHistoryEntry{
		historyEntry(wrongID, 20), historyEntry(badID, 19), historyEntry(truncatedID, 18),
		historyEntry(oversizeID, 17), historyEntry(nonManifestID, 16), historyEntry(prereleaseID, 15),
		historyEntry(buildID, 14), {Txid: "bad", Height: 13},
	}
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: entries, Tip: 21}}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, fetcher, discoveryVerifier(trusted))
	if err != nil || result.Status != DiscoveryStatusNotFound || result.SkipCounts[SkipBadSignature] != 2 || result.SkipCounts[SkipNotManifest] != 2 || result.SkipCounts[SkipOversize] != 1 || result.SkipCounts[SkipUnstable] != 2 || result.SkipCounts[SkipInvalidHistory] != 1 {
		t.Fatalf("skip result=%+v err=%v", result, err)
	}
}

func rawManifestLikeTransaction(t *testing.T, data, filename string, nonce byte) (string, []byte) {
	t.Helper()
	lock, err := EncodeB(BRecord{Data: []byte(data), MediaType: []byte(ManifestMediaType), Encoding: []byte(ManifestEncoding), Filename: []byte(filename)})
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	source := chainhash.DoubleHashH([]byte{nonce})
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &source, UnlockingScript: &empty})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock})
	return tx.TxID().String(), tx.Bytes()
}

func TestDiscoveryCandidateBound(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	entries := make([]txsource.ConfirmedHistoryEntry, DiscoveryMaxCandidates+1)
	for index := range entries {
		entries[index] = historyEntry(fmt.Sprintf("%064x", index+1), 100)
	}
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: entries, Tip: 100}}}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, memoryFetcher{}, discoveryVerifier(key))
	if err != nil || !result.Incomplete || result.IncompleteBound != DiscoveryCandidateBound || result.SkipCounts[SkipFetchFailed] != DiscoveryMaxCandidates || result.SkipCounts[SkipCandidateBound] != 1 {
		t.Fatalf("candidate bound result=%+v err=%v", result, err)
	}
}

func TestDiscoveryVerifierRejectsEmptyTrustedSet(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	txid, raw := manifestTransaction(t, manifestData(t, "v3.9.0", key, 20), 20)
	history := &fakeHistory{pages: map[string]txsource.ConfirmedHistoryPage{"": {Entries: []txsource.ConfirmedHistoryEntry{historyEntry(txid, 1)}, Tip: 2}}}
	verify := func(tag string, checksums, signature []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, signature, nil)
	}
	result, err := DiscoverRelease(t.Context(), testDiscoveryAddress, "v3.8.0", history, memoryFetcher{txid: raw}, verify)
	if err != nil || result.SkipCounts[SkipBadSignature] != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

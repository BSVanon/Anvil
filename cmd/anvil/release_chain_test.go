package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type chainMemorySource struct{ txs map[string][]byte }

func (s *chainMemorySource) FetchRawTx(_ context.Context, txid string) ([]byte, string, error) {
	raw, ok := s.txs[txid]
	if !ok {
		return nil, "", fmt.Errorf("missing %s", txid)
	}
	return append([]byte(nil), raw...), "memory", nil
}

type publishFixture struct {
	opts                   publishOptions
	deps                   publishDeps
	source                 *chainMemorySource
	releaseKey, fundingKey *ec.PrivateKey
	binary                 []byte
	submits                int
}

func newPublishFixture(t *testing.T, fundingSats uint64) *publishFixture {
	t.Helper()
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.MkdirAll(dist, 0700); err != nil {
		t.Fatal(err)
	}
	binary := make([]byte, 1200)
	var seed uint32 = 7
	for i := range binary {
		seed = seed*1664525 + 1013904223
		binary[i] = byte(seed >> 24)
	}
	name := "anvil-linux-amd64"
	if err := os.WriteFile(filepath.Join(dist, name), binary, 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	checksums := []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), checksums, 0644); err != nil {
		t.Fatal(err)
	}
	releaseKey, _ := ec.NewPrivateKey()
	sig, err := anvilrelease.Sign("v3.7.0", checksums, releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "checksums.txt.sig"), anvilrelease.FormatSigFile(sig), 0644); err != nil {
		t.Fatal(err)
	}
	fundingKey, _ := ec.NewPrivateKey()
	keyPath := filepath.Join(root, "funding.key")
	if err := os.WriteFile(keyPath, []byte(fundingKey.Wif()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, lock, err := releasechain.FundingAddress(fundingKey)
	if err != nil {
		t.Fatal(err)
	}
	funding := chainFundingTx(lock, fundingSats)
	source := &chainMemorySource{txs: map[string][]byte{funding.TxID().String(): funding.Bytes()}}
	f := &publishFixture{opts: publishOptions{tag: "v3.7.0", dir: dist, keyPath: keyPath, fundingTxid: funding.TxID().String(), work: filepath.Join(root, "work"), rate: 1000}, source: source, releaseKey: releaseKey, fundingKey: fundingKey, binary: binary}
	f.deps = publishDeps{input: strings.NewReader("PUBLISH\n"), verify: func(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, sig, []*ec.PublicKey{releaseKey.PubKey()})
	}, partSize: 64, fetcher: source, trustedKeys: func() ([]*ec.PublicKey, error) { return []*ec.PublicKey{releaseKey.PubKey()}, nil }}
	f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
		f.submits++
		tx, err := transaction.NewTransactionFromBytes(ef)
		if err != nil {
			return nil, err
		}
		source.txs[tx.TxID().String()] = tx.Bytes()
		return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"}, nil
	}
	return f
}

func TestReleaseChainFullRoundTrip(t *testing.T) {
	f := newPublishFixture(t, 2_000_000)
	var publishOut bytes.Buffer
	if err := runReleasePublish(context.Background(), f.opts, &publishOut, f.deps); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(f.opts.work, "publish-journal.json")
	macKey := deriveJournalMACKey(f.fundingKey)
	defer wipeJournalBytes(macKey)
	journal, err := loadJournal(journalPath, macKey)
	if err != nil {
		t.Fatal(err)
	}
	if f.submits != len(journal.Transactions) {
		t.Fatalf("submits=%d transactions=%d", f.submits, len(journal.Transactions))
	}
	rawJournal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawJournal, []byte(f.fundingKey.Wif())) || bytes.Contains(rawJournal, []byte(f.fundingKey.Hex())) {
		t.Fatal("journal contains funding key material")
	}
	verifyDeps := chainVerifyDeps{fetcher: f.source, verify: f.deps.verify}
	var verifyOut bytes.Buffer
	outDir := filepath.Join(t.TempDir(), "verified")
	if err := runVerifyChain(context.Background(), journal.ManifestTxid, outDir, &verifyOut, verifyDeps); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(outDir, "anvil-linux-amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, f.binary) {
		t.Fatal("verify-chain output differs")
	}

	installed := 0
	rootChecked := false
	upgradeDeps := chainUpgradeDeps{chainVerifyDeps: verifyDeps, current: "3.6.0", binaryName: func() string { return "anvil-linux-amd64" }, beforeInstall: func() { rootChecked = true }, identity: func(string) (binaryIdentity, error) { return binaryIdentity{}, nil }, lock: func(string) (func(), bool, error) { return func() {}, true, nil }, chmod: os.Chmod, apply: func(path string, opts upgradeApplyOptions) error {
		installed++
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(raw, f.binary) {
			return fmt.Errorf("wrong install bytes")
		}
		if opts.target != "v3.7.0" || opts.result == nil {
			return fmt.Errorf("wrong target or no result")
		}
		return nil
	}}
	if err := runUpgradeFromChain(context.Background(), journal.ManifestTxid, chainUpgradeOptions{installDir: t.TempDir(), healthTimeout: time.Second}, upgradeDeps); err != nil {
		t.Fatal(err)
	}
	if installed != 1 || !rootChecked {
		t.Fatalf("installed=%d rootChecked=%v", installed, rootChecked)
	}
	upgradeDeps.current = "9.0.0"
	rootChecked = false
	manifestOnly := upgradeDeps
	manifestOnly.fetcher = manifestOnlyFetcher{f.source, journal.ManifestTxid}
	if err := runUpgradeFromChain(context.Background(), journal.ManifestTxid, chainUpgradeOptions{}, manifestOnly); err != nil {
		t.Fatal(err) // a part fetch fails, so this also proves none was made
	}
	if installed != 1 || rootChecked {
		t.Fatal("older tag installed without --force")
	}
	if err := runUpgradeFromChain(context.Background(), journal.ManifestTxid, chainUpgradeOptions{force: true}, upgradeDeps); err != nil {
		t.Fatal(err)
	}
	if installed != 2 {
		t.Fatal("--force did not permit downgrade")
	}

	unknown, _ := ec.NewPrivateKey()
	badDeps := verifyDeps
	badDeps.verify = func(tag string, checksums, sig []byte) (*ec.PublicKey, error) {
		return anvilrelease.VerifyWithKeys(tag, checksums, sig, []*ec.PublicKey{unknown.PubKey()})
	}
	if _, _, err := fetchVerifiedManifest(context.Background(), journal.ManifestTxid, badDeps); err == nil || !strings.Contains(err.Error(), "unknown release signer") {
		t.Fatalf("unknown signer error=%v", err)
	}

	manifest, err := releasechain.FetchManifest(context.Background(), f.source, journal.ManifestTxid)
	if err != nil {
		t.Fatal(err)
	}
	different := sha256.Sum256([]byte("different binary"))
	differentHex := hex.EncodeToString(different[:])
	manifest.Checksums = []byte(differentHex + "  anvil-linux-amd64\n")
	manifest.Binaries[0].SHA256 = differentHex
	badSig, err := anvilrelease.Sign(manifest.Tag, manifest.Checksums, f.releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Signature = anvilrelease.FormatSigFile(badSig)
	manifestData, err := releasechain.EncodeManifest(*manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestTx := chainBTransaction(t, manifestData, releasechain.ManifestMediaType, releasechain.ManifestEncoding, "anvil-v3.7.0-manifest.json")
	f.source.txs[manifestTx.TxID().String()] = manifestTx.Bytes()
	signedWrong, _, err := fetchVerifiedManifest(context.Background(), manifestTx.TxID().String(), verifyDeps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := releasechain.VerifyBinaryParts(context.Background(), f.source, signedWrong.Binaries[0], t.TempDir()); err == nil || !strings.Contains(err.Error(), "binary SHA-256 mismatch") {
		t.Fatalf("signed wrong checksum error=%v", err)
	}
}

func TestPublishJournalResumeAndConfirmation(t *testing.T) {
	f := newPublishFixture(t, 2_000_000)
	accepted := 2
	calls := 0
	f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
		calls++
		tx, err := transaction.NewTransactionFromBytes(ef)
		if err != nil {
			return nil, err
		}
		if calls <= accepted {
			f.source.txs[tx.TxID().String()] = tx.Bytes()
			return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "MINED"}, nil
		}
		return nil, io.ErrUnexpectedEOF
	}
	if err := runReleasePublish(context.Background(), f.opts, io.Discard, f.deps); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("first run error=%v", err)
	}
	path := filepath.Join(f.opts.work, "publish-journal.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	macKey := deriveJournalMACKey(f.fundingKey)
	defer wipeJournalBytes(macKey)
	journal, err := loadJournal(path, macKey)
	if err != nil {
		t.Fatal(err)
	}
	pending := pendingCount(journal)
	if pending != len(journal.Transactions)-accepted {
		t.Fatalf("pending=%d", pending)
	}
	if err := os.Remove(filepath.Join(f.opts.dir, "anvil-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	resumed := 0
	f.deps.input = strings.NewReader("PUBLISH\n")
	f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
		resumed++
		tx, err := transaction.NewTransactionFromBytes(ef)
		if err != nil {
			return nil, err
		}
		return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"}, nil
	}
	if err := runReleasePublish(context.Background(), f.opts, io.Discard, f.deps); err != nil {
		t.Fatal(err)
	}
	if resumed != pending {
		t.Fatalf("resume broadcast %d, want %d", resumed, pending)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j1, j2 publishJournal
	if err := jsonUnmarshal(before, &j1); err != nil {
		t.Fatal(err)
	}
	if err := jsonUnmarshal(after, &j2); err != nil {
		t.Fatal(err)
	}
	for i := range j1.Transactions {
		if j1.Transactions[i].SidecarSHA256 != j2.Transactions[i].SidecarSHA256 || j1.Transactions[i].SidecarSize != j2.Transactions[i].SidecarSize || j1.Transactions[i].Txid != j2.Transactions[i].Txid {
			t.Fatal("resume rebuilt a signed transaction")
		}
	}

	f2 := newPublishFixture(t, 2_000_000)
	f2.deps.input = strings.NewReader("publish\n")
	broadcasts := 0
	f2.deps.submit = func(context.Context, []byte) (*txrelay.ARCResponse, error) { broadcasts++; return nil, nil }
	if err := runReleasePublish(context.Background(), f2.opts, io.Discard, f2.deps); err != nil {
		t.Fatal(err)
	}
	if broadcasts != 0 {
		t.Fatal("non-PUBLISH answer broadcast transactions")
	}
	if _, err := os.Stat(filepath.Join(f2.opts.work, "publish-journal.json")); err != nil {
		t.Fatal("confirmation refusal did not keep journal")
	}
}

func TestPublishRefusals(t *testing.T) {
	t.Run("plan-only", func(t *testing.T) {
		f := newPublishFixture(t, 2_000_000)
		f.opts.fundingTxid = ""
		broadcasts := 0
		f.deps.submit = func(context.Context, []byte) (*txrelay.ARCResponse, error) { broadcasts++; return nil, nil }
		var out bytes.Buffer
		if err := runReleasePublish(context.Background(), f.opts, &out, f.deps); err != nil {
			t.Fatal(err)
		}
		if broadcasts != 0 || !strings.Contains(out.String(), "exact funding needed") || !strings.Contains(out.String(), "next:") {
			t.Fatalf("unexpected plan output or broadcast: %q, %d", out.String(), broadcasts)
		}
	})
	t.Run("release-key-as-funding", func(t *testing.T) {
		key, _ := ec.NewPrivateKey()
		path := filepath.Join(t.TempDir(), "key")
		if err := os.WriteFile(path, []byte(key.Wif()), 0600); err != nil {
			t.Fatal(err)
		}
		opts := publishOptions{tag: "v3.7.0", keyPath: path, dir: t.TempDir(), work: t.TempDir(), rate: 1000}
		deps := publishDeps{trustedKeys: func() ([]*ec.PublicKey, error) { return []*ec.PublicKey{key.PubKey()}, nil }}
		if err := runReleasePublish(context.Background(), opts, io.Discard, deps); err == nil || !strings.Contains(err.Error(), "release signing key") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("insufficient", func(t *testing.T) {
		f := newPublishFixture(t, 1)
		broadcasts := 0
		f.deps.submit = func(context.Context, []byte) (*txrelay.ARCResponse, error) { broadcasts++; return nil, nil }
		err := runReleasePublish(context.Background(), f.opts, io.Discard, f.deps)
		if err == nil || !strings.Contains(err.Error(), "shortfall") {
			t.Fatalf("error=%v", err)
		}
		if broadcasts != 0 {
			t.Fatal("broadcast despite insufficient funds")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublishMiningFeePolicy(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/policy" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"policy":{"miningFee":{"satoshis":7,"bytes":250}}}`)), Header: make(http.Header)}, nil
	})}
	endpoints := []config.BroadcasterConfig{{Kind: txrelay.BroadcasterARC, URL: "https://arc.invalid"}}
	rate, source := choosePublishRate(context.Background(), 0, endpoints, client)
	if rate != 28 || !strings.Contains(source, "policy") {
		t.Fatalf("rate=%d source=%q", rate, source)
	}
	rate, source = choosePublishRate(context.Background(), 0, []config.BroadcasterConfig{{Kind: txrelay.BroadcasterWhatsOnChain, URL: "https://woc.invalid"}}, client)
	if rate != fallbackPublishRate || !strings.Contains(source, "fallback") {
		t.Fatalf("fallback rate=%d source=%q", rate, source)
	}
}

func chainFundingTx(lock *script.Script, sats uint64) *transaction.Transaction {
	tx := transaction.NewTransaction()
	h := chainhash.DoubleHashH([]byte("cmd funding source"))
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &h, UnlockingScript: &empty, SequenceNumber: transaction.DefaultSequenceNumber})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: sats, LockingScript: lock})
	return tx
}
func chainBTransaction(t *testing.T, data []byte, media, encoding, name string) *transaction.Transaction {
	t.Helper()
	locking, err := releasechain.EncodeB(releasechain.BRecord{Data: data, MediaType: []byte(media), Encoding: []byte(encoding), Filename: []byte(name)})
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	h := chainhash.DoubleHashH(append([]byte(name), data...))
	empty := script.Script{}
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &h, UnlockingScript: &empty, SequenceNumber: transaction.DefaultSequenceNumber})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: locking})
	return tx
}
func jsonUnmarshal(raw []byte, target any) error { return json.Unmarshal(raw, target) }

// manifestOnlyFetcher serves only the manifest transaction.
type manifestOnlyFetcher struct {
	releasechain.Fetcher
	manifest string
}

func (f manifestOnlyFetcher) FetchRawTx(ctx context.Context, txid string) ([]byte, string, error) {
	if txid != f.manifest {
		return nil, "", fmt.Errorf("part %s fetched", txid)
	}
	return f.Fetcher.FetchRawTx(ctx, txid)
}

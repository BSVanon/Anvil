package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestPublishJournalJSONErrorIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "publish-journal.json")
	raw := []byte(`{"` + strings.Repeat("X", 1<<20) + `":0}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := loadJournal(path, []byte("test journal MAC key"))
	if err == nil {
		t.Fatal("journal with unknown field was accepted")
	}
	if len(err.Error()) >= 4096 || !strings.Contains(err.Error(), "publish journal") {
		t.Fatalf("hostile journal produced %d-byte error without stable context: %v", len(err.Error()), err)
	}
}

func TestPublishSingleDashFlagsAreExplicit(t *testing.T) {
	base := []string{"--tag", "v3.7.0", "--funding-key", "key"}
	opts, err := parsePublishOptions(append(append([]string(nil), base...), "-part-size", "1000"))
	if err != nil || !opts.partSizeSet {
		t.Fatalf("single-dash part-size not explicit: opts=%+v error=%v", opts, err)
	}
	if _, err := parsePublishOptions(append(append([]string(nil), base...), "-sat-per-kb", "0")); err == nil || !strings.Contains(err.Error(), "greater than zero") {
		t.Fatalf("single-dash zero fee rate error=%v", err)
	}
}

func TestPublishSingleDashPartSizeResumeConflict(t *testing.T) {
	f, _, _, key := pendingJournalFixture(t)
	defer wipeJournalBytes(key)
	opts, err := parsePublishOptions([]string{
		"--tag", f.opts.tag,
		"--funding-key", f.opts.keyPath,
		"--funding-tx", f.opts.fundingTxid,
		"--dir", f.opts.dir,
		"--work", f.opts.work,
		"-part-size", "2000",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.opts = opts
	err = assertPublishRefusedBeforePrompt(t, f)
	if !strings.Contains(err.Error(), "flags conflict") {
		t.Fatalf("error=%v", err)
	}
}

func TestUpgradeFromChainRejectsSingleDashAllowUnsigned(t *testing.T) {
	if os.Getenv("ANVIL_UPGRADE_FLAG_HELPER") == "1" {
		cmdUpgrade([]string{"--from-chain", "X", "-allow-unsigned"})
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUpgradeFromChainRejectsSingleDashAllowUnsigned$")
	cmd.Env = append(os.Environ(), "ANVIL_UPGRADE_FLAG_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--from-chain cannot be combined with --version or --allow-unsigned") {
		t.Fatalf("upgrade output=%q error=%v", out, err)
	}
}

func TestPublishJournalInvalidScriptStopsBeforePrompt(t *testing.T) {
	f, journalPath, journal, key := pendingJournalFixture(t)
	defer wipeJournalBytes(key)
	index := len(journal.Transactions) - 1
	entry := journal.Transactions[index]
	raw, err := os.ReadFile(sidecarPath(filepath.Join(f.opts.work, publishSidecarDirectory), entry.Txid))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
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
	sidecars := filepath.Join(f.opts.work, publishSidecarDirectory)
	if err := os.WriteFile(sidecarPath(sidecars, entry.Txid), ef, 0600); err != nil {
		t.Fatal(err)
	}
	journal.Transactions[index] = entry
	journal.ManifestTxid = entry.Txid
	if err := newJournalStorage().writeJournal(journalPath, journal, key); err != nil {
		t.Fatal(err)
	}
	err = assertPublishRefusedBeforePrompt(t, f)
	if !strings.Contains(err.Error(), "unlocking script is invalid") {
		t.Fatalf("error=%v", err)
	}
}

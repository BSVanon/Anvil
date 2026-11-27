package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestPublishLargeReleaseInterruptionResumeUsesIdenticalSidecars(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises an incompressible payload over 16 MiB")
	}
	f := newPublishFixture(t, 50_000_000)
	data := make([]byte, 17<<20)
	var seed uint32 = 23
	for i := range data {
		seed = seed*1664525 + 1013904223
		data[i] = byte(seed >> 24)
	}
	name := "anvil-linux-amd64"
	binaryPath := filepath.Join(f.opts.dir, name)
	if err := os.WriteFile(binaryPath, data, 0755); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	checksums := []byte(hex.EncodeToString(digest[:]) + "  " + name + "\n")
	if err := os.WriteFile(filepath.Join(f.opts.dir, "checksums.txt"), checksums, 0644); err != nil {
		t.Fatal(err)
	}
	sig, err := anvilrelease.Sign(f.opts.tag, checksums, f.releaseKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.opts.dir, "checksums.txt.sig"), anvilrelease.FormatSigFile(sig), 0644); err != nil {
		t.Fatal(err)
	}
	f.deps.partSize = releasechain.MaxPartData
	accepted := 5
	var firstRun [][]byte
	f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
		firstRun = append(firstRun, append([]byte(nil), ef...))
		tx, parseErr := transaction.NewTransactionFromBytes(ef)
		if parseErr != nil {
			return nil, parseErr
		}
		if len(firstRun) <= accepted {
			return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "MINED"}, nil
		}
		return nil, io.ErrUnexpectedEOF
	}
	err = runReleasePublish(t.Context(), f.opts, io.Discard, f.deps)
	if err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("first run error=%v", err)
	}
	if len(firstRun) != accepted+3 || !bytes.Equal(firstRun[accepted], firstRun[accepted+1]) || !bytes.Equal(firstRun[accepted], firstRun[accepted+2]) {
		t.Fatalf("ambiguous retry did not reuse byte-identical EF: calls=%d", len(firstRun))
	}
	journalPath := filepath.Join(f.opts.work, "publish-journal.json")
	macKey := deriveJournalMACKey(f.fundingKey)
	defer wipeJournalBytes(macKey)
	journal, err := loadJournal(journalPath, macKey)
	if err != nil {
		t.Fatal(err)
	}
	if pendingCount(journal) != len(journal.Transactions)-accepted {
		t.Fatalf("pending=%d total=%d", pendingCount(journal), len(journal.Transactions))
	}
	info, err := os.Stat(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= 1<<20 {
		t.Fatalf("compact journal grew to %d bytes", info.Size())
	}
	sidecarDir := filepath.Join(f.opts.work, publishSidecarDirectory)
	want := make(map[string][]byte)
	var sidecarBytes int64
	for _, entry := range journal.Transactions {
		raw, readErr := os.ReadFile(sidecarPath(sidecarDir, entry.Txid))
		if readErr != nil {
			t.Fatal(readErr)
		}
		sidecarBytes += int64(len(raw))
		if entry.State == "pending" {
			want[entry.Txid] = raw
		}
	}
	if sidecarBytes <= 16<<20 {
		t.Fatalf("sidecars total %d bytes; test did not enter the former failing class", sidecarBytes)
	}
	if err := os.Remove(binaryPath); err != nil {
		t.Fatal(err)
	}
	resumed := 0
	f.deps.input = strings.NewReader("PUBLISH\n")
	f.deps.submit = func(_ context.Context, ef []byte) (*txrelay.ARCResponse, error) {
		resumed++
		tx, parseErr := transaction.NewTransactionFromBytes(ef)
		if parseErr != nil {
			return nil, parseErr
		}
		if !bytes.Equal(ef, want[tx.TxID().String()]) {
			t.Fatalf("resume submitted changed or non-pending EF %s", tx.TxID())
		}
		delete(want, tx.TxID().String())
		return &txrelay.ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"}, nil
	}
	if err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps); err != nil {
		t.Fatal(err)
	}
	if resumed != len(journal.Transactions)-accepted || len(want) != 0 {
		t.Fatalf("resume submitted=%d remaining=%d", resumed, len(want))
	}
}

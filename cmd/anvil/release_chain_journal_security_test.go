package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txrelay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func pendingJournalFixture(t *testing.T) (*publishFixture, string, *publishJournal, []byte) {
	t.Helper()
	f := newPublishFixture(t, 2_000_000)
	f.deps.input = strings.NewReader("NO\n")
	if err := runReleasePublish(t.Context(), f.opts, io.Discard, f.deps); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.opts.work, "publish-journal.json")
	key := deriveJournalMACKey(f.fundingKey)
	journal, err := loadJournal(path, key)
	if err != nil {
		wipeJournalBytes(key)
		t.Fatal(err)
	}
	return f, path, journal, key
}

func writeUnauthenticatedJournal(t *testing.T, path string, journal *publishJournal) {
	t.Helper()
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertPublishRefusedBeforePrompt(t *testing.T, f *publishFixture) error {
	t.Helper()
	calls := 0
	f.deps.input = strings.NewReader("PUBLISH\n")
	f.deps.submit = func(_ context.Context, _ []byte) (*txrelay.ARCResponse, error) {
		calls++
		return nil, errors.New("must not submit")
	}
	var out bytes.Buffer
	err := runReleasePublish(t.Context(), f.opts, &out, f.deps)
	if err == nil {
		t.Fatal("tampered publish unexpectedly succeeded")
	}
	if calls != 0 || strings.Contains(out.String(), "Type PUBLISH") {
		t.Fatalf("tamper reached prompt or submit: calls=%d output=%q error=%v", calls, out.String(), err)
	}
	return err
}

func TestPublishJournalMACRejectsMetadataTampering(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*publishJournal)
	}{
		{"state", func(j *publishJournal) { j.Transactions[0].State = "accepted" }},
		{"fee", func(j *publishJournal) { j.Transactions[1].Fee++ }},
		{"manifest-txid", func(j *publishJournal) { j.ManifestTxid = strings.Repeat("a", 64) }},
		{"tag", func(j *publishJournal) { j.Tag = "v3.7.1" }},
		{"ordering", func(j *publishJournal) { j.Transactions[1], j.Transactions[2] = j.Transactions[2], j.Transactions[1] }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, path, journal, key := pendingJournalFixture(t)
			defer wipeJournalBytes(key)
			test.mutate(journal)
			writeUnauthenticatedJournal(t, path, journal)
			err := assertPublishRefusedBeforePrompt(t, f)
			if !strings.Contains(err.Error(), "MAC") {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestPublishJournalRefusesOtherVersions(t *testing.T) {
	f, path, journal, key := pendingJournalFixture(t)
	defer wipeJournalBytes(key)
	journal.Version = 1
	if err := newJournalStorage().writeJournal(path, journal, key); err != nil {
		t.Fatal(err)
	}
	err := assertPublishRefusedBeforePrompt(t, f)
	if !strings.Contains(err.Error(), "unsupported publish journal version") {
		t.Fatalf("error=%v", err)
	}
}

func TestPublishJournalRejectsSidecarAndKeyTampering(t *testing.T) {
	t.Run("changed-sidecar-byte", func(t *testing.T) {
		f, _, journal, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		path := sidecarPath(filepath.Join(f.opts.work, publishSidecarDirectory), journal.Transactions[1].Txid)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw[len(raw)/2] ^= 1
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		assertPublishRefusedBeforePrompt(t, f)
	})
	t.Run("swapped-sidecars", func(t *testing.T) {
		f, _, journal, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		dir := filepath.Join(f.opts.work, publishSidecarDirectory)
		first := sidecarPath(dir, journal.Transactions[1].Txid)
		second := sidecarPath(dir, journal.Transactions[2].Txid)
		a, err := os.ReadFile(first)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(second)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(first, b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(second, a, 0600); err != nil {
			t.Fatal(err)
		}
		assertPublishRefusedBeforePrompt(t, f)
	})
	t.Run("different-funding-key", func(t *testing.T) {
		f, _, _, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		other, _ := ec.NewPrivateKey()
		path := filepath.Join(filepath.Dir(f.opts.keyPath), "other-funding.key")
		if err := os.WriteFile(path, []byte(other.Wif()), 0600); err != nil {
			t.Fatal(err)
		}
		f.opts.keyPath = path
		err := assertPublishRefusedBeforePrompt(t, f)
		if !strings.Contains(err.Error(), "MAC") {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("journal-for-another-tag", func(t *testing.T) {
		f, path, journal, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		journal.Tag = "v3.7.1"
		if err := newJournalStorage().writeJournal(path, journal, key); err != nil {
			t.Fatal(err)
		}
		err := assertPublishRefusedBeforePrompt(t, f)
		if !strings.Contains(err.Error(), "flags conflict") {
			t.Fatalf("error=%v", err)
		}
	})
}

func TestPublishJournalMaximumEntryCountLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "publish-journal.json")
	journal := &publishJournal{Version: publishJournalVersion, Tag: "v3.7.0", Rate: 1, PartSize: 1, FundingTxid: strings.Repeat("a", 64), FundingAddress: "address", ChangeAddress: "change", DiscoveryAddress: "discovery", ManifestTxid: strings.Repeat("b", 64)}
	for i := 0; i < releasechain.MaxPublishJournalTransactions; i++ {
		journal.Transactions = append(journal.Transactions, journalTransaction{Kind: "part", Name: "part", Txid: strings.Repeat("c", 64), State: "pending"})
	}
	key := []byte("maximum journal test key")
	if err := newJournalStorage().writeJournal(path, journal, key); err != nil {
		t.Fatal(err)
	}
	if _, err := loadJournal(path, key); err != nil {
		t.Fatalf("maximum legal entry-count journal did not load: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maxPublishJournalData {
		t.Fatalf("journal size=%d cap=%d", info.Size(), maxPublishJournalData)
	}
}

func TestPublishJournalContainsNoTransactionPayload(t *testing.T) {
	_, path, journal, key := pendingJournalFixture(t)
	defer wipeJournalBytes(key)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("raw_hex")) || bytes.Contains(raw, []byte("ef_hex")) {
		t.Fatal("compact journal contains transaction payload")
	}
	if len(raw) > len(journal.Transactions)*1024+4096 {
		t.Fatalf("compact journal is unexpectedly large: %d", len(raw))
	}
}

func TestPublishConfirmationNamesExactRemainingSpend(t *testing.T) {
	f := newPublishFixture(t, 2_000_000)
	f.deps.input = strings.NewReader("NO\n")
	var out bytes.Buffer
	if err := runReleasePublish(t.Context(), f.opts, &out, f.deps); err != nil {
		t.Fatal(err)
	}
	key := deriveJournalMACKey(f.fundingKey)
	defer wipeJournalBytes(key)
	journal, err := loadJournal(filepath.Join(f.opts.work, "publish-journal.json"), key)
	if err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{journal.Tag, journal.ManifestTxid, strconv.Itoa(pendingCount(journal)) + " pending", "exactly " + strconv.FormatUint(journalFee(journal), 10) + " satoshis"} {
		if !strings.Contains(text, want) {
			t.Fatalf("confirmation %q does not contain %q", text, want)
		}
	}
}

func TestPublishJournalDiscoveryCompatibilityAndResumeMatch(t *testing.T) {
	t.Run("old journal is refused with migration instruction", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "publish-journal.json")
		journal := &publishJournal{
			Version: publishJournalVersion, Tag: "v3.7.0", Rate: 1, PartSize: 1,
			ManifestTxid: strings.Repeat("b", 64),
			Transactions: []journalTransaction{{Txid: strings.Repeat("c", 64), State: "pending"}},
		}
		key := []byte("legacy journal test key")
		if err := newJournalStorage().writeJournal(path, journal, key); err != nil {
			t.Fatal(err)
		}
		if _, err := loadJournal(path, key); err == nil || err.Error() != legacyPublishJournalMessage {
			t.Fatalf("error=%v", err)
		}
	})
	t.Run("resume address must match", func(t *testing.T) {
		fixture, _, _, key := pendingJournalFixture(t)
		defer wipeJournalBytes(key)
		fixture.opts.discoveryAddress = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
		err := assertPublishRefusedBeforePrompt(t, fixture)
		if err == nil || !strings.Contains(err.Error(), "flags conflict") {
			t.Fatalf("error=%v", err)
		}
	})
}

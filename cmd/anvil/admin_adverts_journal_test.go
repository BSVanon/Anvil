package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// assertAdvertDone checks a withdrawal admitted and delivered everywhere:
// once settled, that removes its entry and leaves its receipt.
func assertAdvertDone(t *testing.T, dataDir, txid string) {
	t.Helper()
	entries, receipts, err := nodepost.Open(dataDir, 2, nodepost.Dependencies{}).ManualSnapshot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(receipts, func(r nodepost.ManualReceipt) bool { return r.TxID == txid }) &&
		!slices.ContainsFunc(entries, func(e nodepost.Entry) bool { return e.Original.TxID == txid }) {
		assertNoLegacyAdvertFiles(t, dataDir)
		return
	}
	for _, entry := range entries {
		if entry.Kind == nodepost.ManualWithdrawal && entry.Original.TxID == txid && entry.LocalAdmitted &&
			!slices.ContainsFunc(entry.Trackers, func(tracker nodepost.Tracker) bool { return !tracker.Delivered }) {
			assertNoLegacyAdvertFiles(t, dataDir)
			return
		}
	}
	t.Fatalf("no completed receipt for %s in %d journal entries", txid, len(entries))
}

func assertNoLegacyAdvertFiles(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{publication.FileName, "advert-revoke.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no %s, got %v", name, err)
		}
	}
}

func TestAdvertRevokeJournalReadByteLimit(t *testing.T) {
	f := newAdvertAdminFixture(t)
	first := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_first")
	second := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_second")
	post := func(outpoint string) int {
		return f.request(t, http.MethodPost, advertRevokePath, "127.0.0.1:1234", advertTestToken,
			map[string]any{"outpoints": []string{outpoint}}).Code
	}
	// Signed and journaled, the withdrawal waits for settlement.
	if code := post(first.String()); code != http.StatusAccepted {
		t.Fatalf("prepare journal: %d", code)
	}
	path := filepath.Join(f.ops.DataDir, publication.JournalFileName)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Trailing JSON whitespace leaves the journal semantically unchanged.
	tooLarge := append(bytes.Clone(good), bytes.Repeat([]byte(" "), nodepost.ByteCap+1-len(good))...)
	if err := os.WriteFile(path, tooLarge, 0600); err != nil {
		t.Fatal(err)
	}
	f.wirePosting(t, newAdvertTestPoster(f.ops.DataDir), newAdvertFixtureConfig(f.ops.DataDir, f.adv.HostingURL))
	if err := f.ops.RecoverRevocation(t.Context()); err == nil || post(second.String()) != 503 || f.wallet.createCalls != 1 {
		t.Fatalf("oversized journal accepted, recovery error %v and %d wallet actions", err, f.wallet.createCalls)
	}
}

func TestAdvertRevokeWithoutPosterRefusesBeforeWalletAction(t *testing.T) {
	f := newAdvertAdminFixture(t)
	outpoint := f.mint(t, f.adv, overlay.ProtocolSHIP, "tm_example")
	f.ops.Poster = nil
	reply := f.postOutpoint(t, outpoint)
	if reply.Code != http.StatusServiceUnavailable || !bytes.Contains(reply.Body.Bytes(), []byte(`"code":"ERR_ADVERT_UNAVAILABLE"`)) ||
		f.wallet.createCalls != 0 || f.wallet.signCalls != 0 || f.wallet.abortCalls != 0 || f.wallet.sendCalls != 0 {
		t.Fatalf("missing poster returned %d %s, wallet actions %d/%d/%d/%d", reply.Code, reply.Body,
			f.wallet.createCalls, f.wallet.signCalls, f.wallet.abortCalls, f.wallet.sendCalls)
	}
	f.lookup(t, "ls_ship", `{"topics":["tm_example"]}`, outpoint)
	assertNoLegacyAdvertFiles(t, f.ops.DataDir)
}

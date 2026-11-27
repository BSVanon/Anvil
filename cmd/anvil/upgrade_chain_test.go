package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordingFetcher struct {
	manifestOnlyFetcher
	events *[]string
}

func (f recordingFetcher) FetchRawTx(ctx context.Context, txid string) ([]byte, string, error) {
	*f.events = append(*f.events, "fetch")
	return f.manifestOnlyFetcher.FetchRawTx(ctx, txid)
}

// A from-chain install notes the installed binary before it fetches the
// manifest and compares it again once it holds the upgrade lock, so a process
// started from a binary that another upgrade has since replaced stops before
// it fetches a part or installs anything.
func TestChainUpgradeRefusesWhenTheInstalledBinaryChanged(t *testing.T) {
	f := newPublishFixture(t, 2_000_000)
	if err := runReleasePublish(context.Background(), f.opts, io.Discard, f.deps); err != nil {
		t.Fatal(err)
	}
	journal, err := loadJournal(filepath.Join(f.opts.work, "publish-journal.json"), deriveJournalMACKey(f.fundingKey))
	if err != nil {
		t.Fatal(err)
	}
	installDir := t.TempDir()
	var events []string
	identities := []binaryIdentity{{size: 1}, {size: 2}}
	applied := false
	deps := chainUpgradeDeps{
		chainVerifyDeps: chainVerifyDeps{fetcher: recordingFetcher{manifestOnlyFetcher{f.source, journal.ManifestTxid}, &events}, verify: f.deps.verify},
		current:         "3.6.0",
		binaryName:      func() string { return "anvil-linux-amd64" },
		beforeInstall:   func() {},
		identity: func(path string) (binaryIdentity, error) {
			if path != filepath.Join(installDir, "anvil") {
				t.Errorf("inspected %s", path)
			}
			events = append(events, "identity")
			id := identities[0]
			identities = identities[1:]
			return id, nil
		},
		lock:  func(string) (func(), bool, error) { return func() {}, true, nil },
		chmod: os.Chmod,
		apply: func(string, upgradeApplyOptions) error { applied = true; return nil },
	}
	err = runUpgradeFromChain(context.Background(), journal.ManifestTxid, chainUpgradeOptions{installDir: installDir, healthTimeout: time.Second}, deps)
	if err == nil || !strings.Contains(err.Error(), "the installed binary changed while this command was starting") {
		t.Fatalf("err=%v", err) // a part fetch fails with its own error, so this also proves none was made
	}
	if applied {
		t.Fatal("installed after the binary changed")
	}
	if len(events) < 3 || events[0] != "identity" || events[len(events)-1] != "identity" || strings.Count(strings.Join(events, ","), "identity") != 2 {
		t.Fatalf("events=%v; want the first look before any fetch and the second last", events)
	}
}

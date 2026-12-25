package wallet

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

// Fix 4 item 3: a coin_freed marker from before transactional release, its
// one input released outside the wallet transaction and no replacement
// saved. The rerun refuses with the fixed legacy code, signs nothing and keeps
// the marker, so the daemon wallet stays closed. The documented operator step
// (a key-only marker, then the same command) rechecks eligibility and
// recovers.
func TestLegacyCoinFreedMarkerIsFenced(t *testing.T) {
	f := newNoSendLifecycle(t)
	f.build(t)
	n := &nodePostRegtest{noSendNetwork: f.network}
	dir := t.TempDir()
	p := regtestPoster(dir, f, n, f.wallet)
	original := submitRegtestAdvert(t, p, f)
	n.tip += 2
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f.wallet.Close()
	offline, err := openAdvertRecovery(testWIF, filepath.Dir(f.path), f.network, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(offline.Close)
	candidate := nodepost.Candidate{TxID: original, Reference: string(f.ref), Funding: nodePostFixtureFunding(f.raw)}
	if len(candidate.Funding) != 1 {
		t.Fatalf("fixture has %d inputs, want one", len(candidate.Funding))
	}
	action, _, err := offline.recoveryInputs(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err := offline.provider.Database.CreateRepositories().Outputs.RecreateSpentOutputs(t.Context(), action.ID); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "nodepost-recovery")
	if err := os.WriteFile(marker, []byte(`{"key":"`+nodePostTopic+`","stage":"coin_freed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if offline.AdvertOriginalHolds(t.Context(), candidate) {
		t.Fatal("the released input still reads as held")
	}
	actions := outgoingActions(t, offline)
	for range 2 { // a rerun cannot change the state
		id, err := p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF), offline.AdvertOriginalHolds)
		if id != "" || !errors.Is(err, nodepost.ErrLegacyRelease) || err.Error() != "nodepost_coin_freed_legacy_release" ||
			!nodepost.RecoveryInterrupted(dir) || !nodepost.RecoveryCoinFreed(dir, nodePostTopic) {
			t.Fatalf("legacy marker: id=%q err=%v marker=%v", id, err, nodepost.RecoveryInterrupted(dir))
		}
		if got := outgoingActions(t, offline); got != actions {
			t.Fatalf("the wallet created %d new actions", got-actions)
		}
	}
	// The documented step: the marker holds only the key, then the same run.
	if err := os.WriteFile(marker, []byte(nodePostTopic), 0600); err != nil {
		t.Fatal(err)
	}
	n.strictChecked = nil
	id, err := p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF), offline.AdvertOriginalHolds)
	if err != nil || id == "" || id == original || nodepost.RecoveryInterrupted(dir) || len(n.strictChecked) != 1 {
		t.Fatalf("key-only marker rerun: id=%q err=%v checked=%v", id, err, n.strictChecked)
	}
	requireNodePostInputClaims(t, offline, f.raw, id, true)
	status, pending, err := p.Status(nodePostTopic)
	if err != nil || !pending || status.Replacement != id {
		t.Fatalf("replacement not saved beside the original: %+v %t %v", status, pending, err)
	}
}

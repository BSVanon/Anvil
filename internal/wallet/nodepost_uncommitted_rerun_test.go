package wallet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

// Fix 2 item 1 (reviewer repro, real wallet): a failure after the release
// checkpoint, or after the signed checkpoint, rolls the wallet transaction
// back while the marker says coin_freed or replacement_signed. A mined
// competitor then spends input three to depth six. The rerun re-checks every
// input, clears the marker because the original still holds them all, and the
// wallet signs and claims nothing new.
func TestUncommittedRerunRefusesAfterInputSpent(t *testing.T) {
	for _, stage := range []string{"coin_freed", "replacement_signed"} {
		t.Run(stage, func(t *testing.T) {
			f := newNoSendLifecycle(t)
			n := &nodePostRegtest{noSendNetwork: f.network}
			buildMultiInputNodePost(t, f, n, func(string) { f.network.mine(t, f.raw.TxID()) })
			fee := f.changes(t, f.funding)[0]
			dir := t.TempDir()
			p := regtestPoster(dir, f, n, f.wallet)
			original := submitRegtestAdvert(t, p, f)
			n.tip += 2
			competitor := spendOnlyInput(t, f.wallet, fee, 200)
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
			prepare := offline.PrepareAdvertReplacement(testWIF)
			stop := errors.New("transient failure before the wallet commit")
			_, err = p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
				run, err := prepare(ctx, c, previous, resuming)
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
					return run(ctx, func(c *nodepost.Candidate) error {
						if err := checkpoint(c); err != nil {
							return err
						}
						if (c == nil) == (stage == "coin_freed") {
							return stop
						}
						return nil
					})
				}, nil
			}, offline.AdvertOriginalHolds)
			if err == nil || !nodepost.RecoveryInterrupted(dir) || nodepost.RecoveryCoinFreed(dir, nodePostTopic) != (stage == "coin_freed") {
				t.Fatalf("interruption: %v", err)
			}
			requireNodePostInputClaims(t, offline, f.raw, original, true)
			if err := n.broadcast(competitor.Bytes()); err != nil {
				t.Fatal(err)
			}
			f.network.mine(t, competitor.TxID())
			n.tip += 5
			// The providers now see input three spent; inputs one and two
			// are still unspent.
			n.strictSpent = map[string]bool{nodePostFixtureFunding(f.raw)[2]: true}
			n.strictChecked = nil
			before := outgoingActions(t, offline)
			id, err := p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF), offline.AdvertOriginalHolds)
			if id != "" || !errors.Is(err, nodepost.ErrReplacement) || nodepost.RecoveryInterrupted(dir) ||
				!slices.Equal(n.strictChecked, nodePostFixtureFunding(f.raw)) {
				t.Fatalf("rerun: id=%q err=%v checked=%v", id, err, n.strictChecked)
			}
			if after := outgoingActions(t, offline); after != before {
				t.Fatalf("the wallet created %d new actions", after-before)
			}
			requireNodePostInputClaims(t, offline, f.raw, original, true)
		})
	}
}

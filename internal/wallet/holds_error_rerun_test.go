package wallet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

// Same setup as TestUncommittedRerunRefusesAfterInputSpent, but the rerun's
// holds read-back fails once (a transient wallet read error or failed open,
// which the CLI maps to false). The real wallet must not release, sign or
// claim a new replacement while input three is spent at depth six.
func TestRerunWithFailedHoldsReadSignsNothingNew(t *testing.T) {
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
			if err == nil || !nodepost.RecoveryInterrupted(dir) {
				t.Fatalf("interruption: %v", err)
			}
			requireNodePostInputClaims(t, offline, f.raw, original, true)
			if err := n.broadcast(competitor.Bytes()); err != nil {
				t.Fatal(err)
			}
			f.network.mine(t, competitor.TxID())
			n.tip += 5
			n.strictSpent = map[string]bool{nodePostFixtureFunding(f.raw)[2]: true}
			n.strictChecked = nil
			before := outgoingActions(t, offline)
			calls := 0
			flaky := func(ctx context.Context, c nodepost.Candidate) bool {
				calls++
				if calls == 1 {
					return false // one transient read error
				}
				return offline.AdvertOriginalHolds(ctx, c)
			}
			id, err := p.ReplaceOfflineChecked(t.Context(), lock, nodePostTopic, offline.PrepareAdvertReplacement(testWIF), flaky)
			after := outgoingActions(t, offline)
			t.Logf("rerun id=%q err=%v newActions=%d strictChecked=%v holdsCalls=%d", id, err, after-before, n.strictChecked, calls)
			if id != "" || after != before {
				t.Fatalf("%s rerun after one failed holds read signed new replacement %s while input three is spent (new actions %d, checks %v)", stage, id, after-before, n.strictChecked)
			}
		})
	}
}

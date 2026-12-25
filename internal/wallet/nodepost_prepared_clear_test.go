package wallet

import (
	"context"
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

// The prepared rerun clears its marker only after the wallet confirms the
// original still claims all three inputs; nothing is signed or claimed.
func TestPreparedRerunClearsHeldMarker(t *testing.T) {
	r := newPreparedRerun(t)
	asked := 0
	holds := func(ctx context.Context, c nodepost.Candidate) bool {
		asked++
		return r.offline.AdvertOriginalHolds(ctx, c)
	}
	id, err := r.p.ReplaceOfflineChecked(t.Context(), r.lock, nodePostTopic, r.offline.PrepareAdvertReplacement(testWIF), holds)
	if id != "" || !errors.Is(err, nodepost.ErrReplacement) || nodepost.RecoveryInterrupted(r.dir) || asked != 1 {
		t.Fatalf("held prepared rerun: id=%q err=%v asked=%d", id, err, asked)
	}
	requireNodePostInputClaims(t, r.offline, r.f.raw, r.original, true)
	if got := outgoingActions(t, r.offline); got != r.actions {
		t.Fatalf("the wallet created %d new actions", got-r.actions)
	}
	status, pending, err := r.p.Status(nodePostTopic)
	if err != nil || !pending || status.Replacement != "" || status.TxID != r.original {
		t.Fatalf("original entry after clearing: %+v %t %v", status, pending, err)
	}
	// A later fresh run is refused for the same reason.
	if id, err := r.p.ReplaceOfflineChecked(t.Context(), r.lock, nodePostTopic, r.offline.PrepareAdvertReplacement(testWIF), holds); id != "" ||
		!errors.Is(err, nodepost.ErrReplacement) || nodepost.RecoveryInterrupted(r.dir) || asked != 1 {
		t.Fatalf("fresh rerun: id=%q err=%v asked=%d", id, err, asked)
	}
}

// A claim the wallet cannot confirm keeps the marker in place.
func TestPreparedRerunKeepsMarkerWithoutClaims(t *testing.T) {
	r := newPreparedRerun(t)
	original := nodepost.Candidate{TxID: r.original, Reference: string(r.f.ref), Funding: nodePostFixtureFunding(r.f.raw)}
	action, _, err := r.offline.recoveryInputs(t.Context(), original)
	if err != nil {
		t.Fatal(err)
	}
	// An older release outside the wallet transaction freed the inputs.
	if err := r.offline.provider.Database.CreateRepositories().Outputs.RecreateSpentOutputs(t.Context(), action.ID); err != nil {
		t.Fatal(err)
	}
	if r.offline.AdvertOriginalHolds(t.Context(), original) {
		t.Fatal("released inputs still read as held")
	}
	id, err := r.p.ReplaceOfflineChecked(t.Context(), r.lock, nodePostTopic, r.offline.PrepareAdvertReplacement(testWIF), r.offline.AdvertOriginalHolds)
	if id != "" || !errors.Is(err, nodepost.ErrOffline) || !nodepost.RecoveryInterrupted(r.dir) {
		t.Fatalf("unconfirmed claims: id=%q err=%v", id, err)
	}
	if got := outgoingActions(t, r.offline); got != r.actions {
		t.Fatalf("the wallet created %d new actions", got-r.actions)
	}
}

// Once the wallet committed a replacement, a rerun finishes it even though
// input three is now reported spent: the committed path is unchanged.
func TestCommittedReplacementResumesAfterSpendReport(t *testing.T) {
	r := newPreparedRerun(t)
	r.n.spender = ""
	stop := errors.New("fixture stops after the wallet commit")
	prepare := r.offline.PrepareAdvertReplacement(testWIF)
	var saved string
	_, err := r.p.ReplaceOfflineChecked(t.Context(), r.lock, nodePostTopic, func(ctx context.Context, c nodepost.Candidate, previous *nodepost.Candidate, resuming bool) (func(context.Context, func(*nodepost.Candidate) error) (nodepost.Candidate, error), error) {
		run, err := prepare(ctx, c, previous, resuming)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, checkpoint func(*nodepost.Candidate) error) (nodepost.Candidate, error) {
			replacement, err := run(ctx, checkpoint)
			saved = replacement.TxID
			if err != nil {
				return replacement, err
			}
			return replacement, stop
		}, nil
	}, r.offline.AdvertOriginalHolds)
	if saved == "" || !errors.Is(err, nodepost.ErrOffline) || !nodepost.RecoveryInterrupted(r.dir) {
		t.Fatalf("commit interruption: saved=%q err=%v", saved, err)
	}
	requireNodePostInputClaims(t, r.offline, r.f.raw, saved, true)
	r.n.spender = "reported-after-commit"
	r.n.strictChecked = nil
	asked := 0
	id, err := r.p.ReplaceOfflineChecked(t.Context(), r.lock, nodePostTopic, r.offline.PrepareAdvertReplacement(testWIF), func(ctx context.Context, c nodepost.Candidate) bool {
		asked++
		held := r.offline.AdvertOriginalHolds(ctx, c)
		if held {
			t.Fatal("the committed replacement's claims read as the original's")
		}
		return held
	})
	if err != nil || id != saved || nodepost.RecoveryInterrupted(r.dir) || asked != 1 || len(r.n.strictChecked) != 0 {
		t.Fatalf("committed resume: id=%q saved=%q err=%v asked=%d checked=%v", id, saved, err, asked, r.n.strictChecked)
	}
	requireNodePostInputClaims(t, r.offline, r.f.raw, saved, true)
}

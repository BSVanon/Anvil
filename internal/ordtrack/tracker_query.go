package ordtrack

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/syndtr/goleveldb/leveldb"
)

// Latest returns origin's effective content at its current location. An
// origin this node does not track serves as its own latest content.
func (t *Tracker) Latest(origin string) (string, error) {
	_, contentAt, _, err := t.ResolveVersion(origin, -1)
	if errors.Is(err, content.ErrNotTracked) {
		return origin, nil
	}
	return contentAt, err
}

// At returns origin's version seq, 0 being the origin.
func (t *Tracker) At(origin string, seq int) (string, error) {
	outpoint, _, _, err := t.ResolveVersion(origin, seq)
	if errors.Is(err, content.ErrNotTracked) && seq == 0 {
		return origin, nil
	}
	return outpoint, err
}

// ResolveVersion returns the location named by spend sequence seq, the most
// recent inscription at or before that location, and whether the location is
// still unmined. Sequence -1 names the current location.
func (t *Tracker) ResolveVersion(origin string, seq int) (outpoint, contentOutpoint string, pending bool, err error) {
	resolved, err := t.ResolveVersionAt(origin, seq)
	if err != nil {
		return "", "", false, err
	}
	return resolved.Outpoint, resolved.ContentOutpoint, resolved.Pending, nil
}

var (
	errReadVersionLocator   = errclass.Fixed("read version locator")
	errReadVersion          = errclass.Fixed("read version")
	errCheckBestChainAnchor = errclass.Fixed("check best-chain anchors")
)

// ResolveVersionAt resolves relativeSeq from locator. locator may be an
// origin or any recorded location in its chain. The returned Seq is always
// counted from the origin.
func (t *Tracker) ResolveVersionAt(locator string, relativeSeq int) (content.VersionLocation, error) {
	return t.resolveVersionAt(context.Background(), locator, relativeSeq, false)
}

// ResolveWatchedVersionAt permits operator-only reads of quiet origins.
func (t *Tracker) ResolveWatchedVersionAt(ctx context.Context, locator string, relativeSeq int) (content.VersionLocation, error) {
	return t.resolveVersionAt(ctx, locator, relativeSeq, true)
}

type WatchedLink struct {
	Origin, Outpoint, Prev, Content string
	Seq                             int
}

// WatchedLinkAt reads an absolute sequence of an origin, including quiet
// origins. The caller checks its linkage to an independently reconciled tip.
func (t *Tracker) WatchedLinkAt(ctx context.Context, origin string, seq int) (WatchedLink, error) {
	if err := ctx.Err(); err != nil {
		return WatchedLink{}, err
	}
	if seq < 0 || seq > maxLinks {
		return WatchedLink{}, content.ErrNoVersion
	}
	snapshot, err := t.db.db.GetSnapshot()
	if err != nil {
		return WatchedLink{}, err
	}
	defer snapshot.Release()
	l, err := readVersion(snapshot, origin, seq)
	if errors.Is(err, leveldb.ErrNotFound) {
		return WatchedLink{}, content.ErrNoVersion
	}
	if err != nil {
		return WatchedLink{}, err
	}
	return WatchedLink{Origin: origin, Outpoint: l.Outpoint, Prev: l.Prev, Content: l.Content, Seq: l.Seq}, ctx.Err()
}

func (t *Tracker) resolveVersionAt(ctx context.Context, locator string, relativeSeq int, watch bool) (content.VersionLocation, error) {
	ref, err := t.db.location(locator)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return content.VersionLocation{}, content.ErrNotTracked
		}
		return content.VersionLocation{}, fmt.Errorf("%w %s: %w", errReadVersionLocator, locator, err)
	}
	if !watch && t.quiet(ref.Origin) {
		return content.VersionLocation{}, content.ErrNotTracked
	}
	if err := t.reconcileMined(ctx, ref.Origin); err != nil {
		return content.VersionLocation{}, fmt.Errorf("%w: %w", errCheckBestChainAnchor, err)
	}
	t.mu.Lock()
	ch := t.chains[ref.Origin]
	if ch == nil || !ch.tracked {
		t.mu.Unlock()
		return content.VersionLocation{}, content.ErrNotTracked
	}
	latest, versions := ch.latest, ch.m.Versions
	t.mu.Unlock()
	absoluteSeq := relativeSeq
	switch {
	case relativeSeq == -1:
		absoluteSeq = latest.Seq
	case relativeSeq < -1 || relativeSeq > maxLinks || ref.Seq > maxLinks-relativeSeq:
		return content.VersionLocation{}, content.ErrNoVersion
	default:
		absoluteSeq = ref.Seq + relativeSeq
	}
	if absoluteSeq < ref.Seq || absoluteSeq >= versions {
		return content.VersionLocation{}, content.ErrNoVersion
	}
	l := latest
	if absoluteSeq != latest.Seq {
		l, err = t.db.version(ref.Origin, absoluteSeq)
		if err != nil {
			return content.VersionLocation{}, fmt.Errorf("%w %d of %s: %w", errReadVersion, absoluteSeq, ref.Origin, err)
		}
	}
	stable := false
	if l.Status == statusMined {
		if best, heightErr := t.cfg.Chain.CurrentHeight(ctx); heightErr == nil && best >= l.Height {
			stable = best-l.Height+1 >= immutableConfirmations
		}
	}
	return content.VersionLocation{Origin: ref.Origin, Outpoint: l.Outpoint, ContentOutpoint: l.Content, Seq: absoluteSeq, Pending: l.Status == statusPending, Immutable: stable}, nil
}

// RecordedOrigin returns a tracked locator's origin from LevelDB and the
// in-memory tracking set. It deliberately does not reconcile chain anchors.
func (t *Tracker) RecordedOrigin(locator string) (string, error) {
	ref, err := t.db.location(locator)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return "", content.ErrNotTracked
		}
		return "", fmt.Errorf("read version locator %s: %w", locator, err)
	}
	t.mu.Lock()
	ch := t.chains[ref.Origin]
	tracked := ch != nil && ch.tracked
	t.mu.Unlock()
	if !tracked || t.quiet(ref.Origin) {
		return "", content.ErrNotTracked
	}
	return ref.Origin, nil
}

// History returns every version outpoint of a tracked origin, in order.
func (t *Tracker) History(origin string) []string {
	if t.quiet(origin) {
		return nil
	}
	if err := t.reconcileMined(context.Background(), origin); err != nil {
		t.log.Warn("check version history anchors failed", "error_class", netguard.ErrorClass(err))
		return nil
	}
	t.mu.Lock()
	ch := t.chains[origin]
	tracked := ch != nil && ch.tracked
	t.mu.Unlock()
	if !tracked {
		return nil
	}
	out, err := t.db.versionOutpoints(origin, maxLinks)
	if err != nil {
		t.log.Warn("read version history failed", "error_class", netguard.ErrorClass(err))
	}
	return out
}

// Stats returns the tracker's and its spend watch's counters.
func (t *Tracker) Stats() map[string]int64 {
	t.mu.Lock()
	var origins, pending int64
	for _, ch := range t.chains {
		if ch.tracked {
			origins++
			pending += int64(len(ch.pending))
		}
	}
	t.mu.Unlock()
	polls, pollErrors := t.watch.Stats()
	return map[string]int64{
		"ordtrack_origins": origins, "ordtrack_pending": pending, "ordtrack_rollbacks": t.rollbacks.Load(),
		"spendwatch_polls": polls, "spendwatch_poll_errors": pollErrors,
		"ordtip_gossip_applied": t.gossipApplied.Load(), "ordtip_gossip_rejected": t.gossipRejected.Load(),
	}
}

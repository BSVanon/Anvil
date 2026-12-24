package nodepost

import (
	"slices"
	"strings"
	"time"
)

// parentKey names the parent a withdrawal is linked to. A native withdrawal
// records it in its intent; a v3.10.1 withdrawal import is linked to a
// journaled v3.10.1 mint it spends (spendsLegacyMint).
func parentKey(entries []Entry, e Entry) string {
	if e.Intent != nil {
		return e.Intent.Parent
	}
	inputs := e.legacyInputs()
	for _, parent := range entries {
		if spendsLegacyMint(parent, inputs) {
			return parent.Key
		}
	}
	return ""
}

// legacyInputs returns the inputs of a v3.10.1 withdrawal import, read from
// its stored BEEF, or nothing for any other entry.
func (e Entry) legacyInputs() []string {
	if e.Intent != nil || e.Kind != LegacyDelivery || !e.Withdrawal() {
		return nil
	}
	inputs, _ := e.Legacy.spends()
	return inputs
}

// spendsLegacyMint reports inputs that spend an output of parent, a v3.10.1
// mint import, matched by input txid against the mint's outcome. The link is
// derived, never stored, and ends with the mint's removal, whose hand-off
// gives the import its trackers.
func spendsLegacyMint(parent Entry, inputs []string) bool {
	return parent.Kind == LegacyDelivery && parent.AdvertMint() &&
		slices.ContainsFunc(inputs, func(coin string) bool { return strings.HasPrefix(coin, parent.Outcome+".") })
}

// AwaitsParent reports a withdrawal of part of a mint whose parent entry is
// still journaled. Such a withdrawal is neither admitted locally nor sent to a
// tracker until the parent is removed, so every store receives the whole mint
// before the withdrawal. Chain posting of the withdrawal is not delayed.
func AwaitsParent(entries []Entry, e Entry) bool {
	parent := parentKey(entries, e)
	return parent != "" && slices.ContainsFunc(entries, func(p Entry) bool { return p.Key == parent })
}

// Orphaned reports a withdrawal that still names a parent the journal no
// longer holds. The hand-off clears Parent in the write that removes the
// parent, so this is only reached through an incomplete restore. Such a
// withdrawal is held: never signed, admitted or sent, until a complete copy
// of the journal is restored.
func Orphaned(entries []Entry, e Entry) bool {
	return parentKey(entries, e) != "" && !AwaitsParent(entries, e)
}

// handOff runs in the journal write that removes a finished parent. Each of
// a native parent's native withdrawals gets exactly the parent's delivered
// trackers, limited to the withdrawal's topics and not yet delivered, and a
// delivery window starting now. A tracker the parent dropped by expiry, or one
// configured after the mint, never receives the withdrawal. A native
// withdrawal of a v3.10.1 mint import also keeps its own trackers, the ones
// the node published to when it was reserved (RouteWithdrawal): v3.10.1 did
// not keep the list of trackers that already took the mint, so only those can
// reach a tracker that took it before the upgrade. Clearing Parent marks the
// hand-off, so a handed-off withdrawal is told apart from one whose parent is
// missing. A v3.10.1 import's link is derived, so the parent's removal ends it.
// A v3.10.1 import keeps its own trackers (its imported ones, plus any earlier
// parent's hand-off) and adds this parent's: v3.10.1 removed a tracker from a
// mint's owed list once delivered, so a tracker that took the mint before the
// upgrade is still owed the withdrawal only through the import's own list.
func (j *journal) handOff(parent record, now time.Time) {
	for i := range j.Entries {
		child := &j.Entries[i]
		if (child.Intent == nil || child.Intent.Parent != parent.Key) && !spendsLegacyMint(parent, child.legacyInputs()) {
			continue
		}
		var childTopics []string
		var trackers []Tracker
		if child.Intent != nil {
			childTopics = child.Intent.Topics
			if parent.Kind == LegacyDelivery && !child.Lost() {
				trackers = slices.Clone(child.Trackers)
			}
		} else {
			childTopics = child.Legacy.Topics
			trackers = slices.Clone(child.Trackers)
		}
		for _, tracker := range parent.Trackers {
			topics := slices.DeleteFunc(slices.Clone(tracker.Topics), func(topic string) bool {
				return !slices.Contains(childTopics, topic)
			})
			// A lost withdrawal is never delivered anywhere.
			if tracker.Delivered && len(topics) > 0 && !child.Lost() {
				trackers = mergeTracker(trackers, Tracker{URL: tracker.URL, Topics: topics})
			}
		}
		child.Trackers, child.FirstSeen = trackers, now.UTC()
		if child.Intent != nil {
			intent := *child.Intent
			intent.Parent = ""
			child.Intent = &intent
		}
	}
}

// mergeTracker adds t, or its topics to the tracker with its URL.
func mergeTracker(trackers []Tracker, t Tracker) []Tracker {
	i := slices.IndexFunc(trackers, func(old Tracker) bool { return old.URL == t.URL })
	if i < 0 {
		return append(trackers, t)
	}
	merged := slices.Clone(trackers)
	merged[i].Topics = slices.Clone(merged[i].Topics)
	for _, topic := range t.Topics {
		if !slices.Contains(merged[i].Topics, topic) {
			merged[i].Topics = append(merged[i].Topics, topic)
		}
	}
	return merged
}

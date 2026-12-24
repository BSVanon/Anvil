package nodepost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/bsv-blockchain/go-sdk/overlay"
	admintoken "github.com/bsv-blockchain/go-sdk/overlay/admin-token"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// PublishedCap bounds the records of finished mints kept in the journal.
// Past it the oldest record is dropped, and its outpoints fall back to the
// current tracker set, as for an advert published before v3.10.2.
const PublishedCap = 128

// PublishedTracker is a tracker that took a finished mint, with its topics.
type PublishedTracker struct {
	URL    string   `json:"url"`
	Topics []string `json:"topics"`
}

// PublishedMint remembers who took a mint after its entry left the journal,
// so a later withdrawal of one of its outputs goes to those trackers (with,
// for a multi-input withdrawal, the union over its other inputs).
// It is not an entry: it covers no name and records no transaction.
// Imported marks the record of a v3.10.1 mint import. v3.10.1 did not keep
// the list of trackers that already took the mint, so Trackers lists only
// those that took it after the upgrade, and a withdrawal of its outputs also
// goes to the trackers the node publishes to now. The checksum covers it; a
// native record omits it, so its JSON and checksum are unchanged.
type PublishedMint struct {
	TxID      string             `json:"txid"`
	Trackers  []PublishedTracker `json:"trackers"`
	Outpoints []string           `json:"outpoints"`
	Imported  bool               `json:"imported,omitempty"`
	Checksum  string             `json:"checksum,omitempty"`
}

func (r PublishedMint) checksum() string {
	r.Checksum = ""
	data, _ := json.Marshal(r)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (j journal) publishedValid() bool {
	if len(j.Published) > PublishedCap {
		return false
	}
	txids := make(map[string]bool, len(j.Published))
	for _, r := range j.Published {
		if !validTxID(r.TxID) || txids[r.TxID] || r.Trackers == nil || len(r.Outpoints) == 0 ||
			!validOutpoints(r.Outpoints) || r.Checksum != r.checksum() ||
			slices.ContainsFunc(r.Outpoints, func(o string) bool { return !strings.HasPrefix(o, r.TxID+".") }) {
			return false
		}
		txids[r.TxID] = true
		urls := make(map[string]bool, len(r.Trackers))
		for _, t := range r.Trackers {
			if t.URL == "" || strings.TrimSpace(t.URL) != t.URL || urls[t.URL] || !validTopics(t.Topics) {
				return false
			}
			urls[t.URL] = true
		}
	}
	return true
}

// recordPublished runs in the write that removes a finished mint or import.
// It keeps the trackers that took it and its advert outputs that no settled
// withdrawal of ours has spent.
func (j *journal) recordPublished(entry Entry, winner Candidate) {
	beef, _, id, err := transaction.ParseBeef(winner.Signed)
	if err != nil || beef == nil || id == nil || id.String() != winner.TxID {
		return
	}
	tx := beef.FindTransactionByHash(id)
	if tx == nil {
		return
	}
	spent := make(map[string]bool)
	for _, e := range j.Entries {
		if e.Withdrawal() && e.SettledAsOurs() {
			for _, coin := range e.fundedBy() {
				spent[coin] = true
			}
		}
	}
	r := PublishedMint{TxID: winner.TxID, Trackers: []PublishedTracker{}, Imported: entry.Kind == LegacyDelivery}
	for i, out := range tx.Outputs {
		ad := admintoken.Decode(out.LockingScript)
		outpoint := (transaction.Outpoint{Txid: *id, Index: uint32(i)}).String() // #nosec G115 -- output index of a parsed transaction.
		if ad != nil && (ad.Protocol == overlay.ProtocolSHIP || ad.Protocol == overlay.ProtocolSLAP) && !spent[outpoint] {
			r.Outpoints = append(r.Outpoints, outpoint)
		}
	}
	for _, t := range entry.Trackers {
		if t.Delivered {
			r.Trackers = append(r.Trackers, PublishedTracker{URL: t.URL, Topics: slices.Clone(t.Topics)})
		}
	}
	j.Published = slices.DeleteFunc(j.Published, func(old PublishedMint) bool { return old.TxID == r.TxID })
	if len(r.Outpoints) == 0 {
		return
	}
	r.Checksum = r.checksum()
	j.Published = append(j.Published, r)
	if len(j.Published) > PublishedCap {
		j.Published = slices.Delete(j.Published, 0, len(j.Published)-PublishedCap)
	}
}

// forgetSpent runs when a withdrawal settles as ours. A record with no
// outpoint left is dropped.
func (j *journal) forgetSpent(coins []string) {
	kept := j.Published[:0]
	for _, r := range j.Published {
		left := slices.DeleteFunc(slices.Clone(r.Outpoints), func(o string) bool { return slices.Contains(coins, o) })
		if len(left) == len(r.Outpoints) {
			kept = append(kept, r)
			continue
		}
		if len(left) > 0 {
			r.Outpoints = left
			r.Checksum = r.checksum()
			kept = append(kept, r)
		}
	}
	j.Published = kept
}

// Route is the tracker choice for a withdrawal of advert outputs.
type Route struct {
	Parent   string    // a journaled mint the withdrawal waits for; trackers come from the hand-off
	Trackers []Tracker // the trackers to reserve; with a Parent, only for a v3.10.1 mint import's
}

// RouteWithdrawal is the one tracker choice for every withdrawal of named
// advert outputs, automatic or manual:
//  1. outputs of a journaled mint: link to it (R2/R3), once it has settled;
//     a journaled v3.10.1 mint import's link also carries current, which the
//     hand-off keeps beside the mint's delivered trackers;
//  2. otherwise, the union over its inputs of the trackers recorded as having
//     taken each input's mint;
//  3. an input with no record, or whose record is a v3.10.1 mint import's,
//     adds current, the trackers the node publishes to now. v3.10.1 did not
//     keep the list of trackers that already took a mint, so only current
//     can reach them.
//
// Every holder of any input must see the spend; a tracker that never held an
// input admits nothing for it. Topics are cut down to the withdrawal's.
// ErrPending means an output belongs to a journaled mint that hasn't settled
// as itself, or the outputs span a journaled mint and other transactions (a
// finished mint or a second journaled mint); nothing was reserved, and the
// answer holds until every journaled parent has finished.
func (p *Poster) RouteWithdrawal(outpoints, topics []string, current []Tracker) (Route, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, err := p.load()
	if err != nil {
		return Route{}, ErrPending
	}
	return j.route(outpoints, topics, current)
}

func (j journal) route(outpoints, topics []string, current []Tracker) (Route, error) {
	var trackers []Tracker
	add := func(url string, from []string) {
		var cut []string
		for _, topic := range topics {
			if slices.Contains(from, topic) {
				cut = append(cut, topic)
			}
		}
		if len(cut) == 0 {
			return
		}
		i := slices.IndexFunc(trackers, func(t Tracker) bool { return t.URL == url })
		if i < 0 {
			trackers = append(trackers, Tracker{URL: url, Topics: cut})
			return
		}
		for _, topic := range cut {
			if !slices.Contains(trackers[i].Topics, topic) {
				trackers[i].Topics = append(trackers[i].Topics, topic)
			}
		}
	}
	for _, e := range j.Entries {
		if !e.AdvertMint() {
			continue
		}
		ids := []string{e.Outcome, e.Original.TxID}
		if e.Replacement != nil {
			ids = append(ids, e.Replacement.TxID)
		}
		mine := func(o string) bool {
			return slices.ContainsFunc(ids, func(id string) bool { return id != "" && strings.HasPrefix(o, id+".") })
		}
		if !slices.ContainsFunc(outpoints, mine) {
			continue
		}
		settled := e.Kind == LegacyDelivery || e.SettledAsOurs()
		if !settled || slices.ContainsFunc(outpoints, func(o string) bool { return !strings.HasPrefix(o, e.Outcome+".") }) {
			return Route{}, ErrPending
		}
		if e.Kind == LegacyDelivery {
			// v3.10.1 did not keep who already took it; the hand-off keeps these.
			for _, t := range current {
				add(t.URL, t.Topics)
			}
		}
		return Route{Parent: e.Key, Trackers: trackers}, nil
	}
	unrecorded := len(outpoints) == 0
	for _, o := range outpoints {
		i := slices.IndexFunc(j.Published, func(r PublishedMint) bool { return slices.Contains(r.Outpoints, o) })
		if i < 0 || j.Published[i].Imported {
			// No record, or a v3.10.1 import's record that lacks the
			// trackers which took the mint before the upgrade.
			unrecorded = true
		}
		if i < 0 {
			continue
		}
		for _, t := range j.Published[i].Trackers {
			add(t.URL, t.Topics)
		}
	}
	if unrecorded {
		for _, t := range current {
			add(t.URL, t.Topics)
		}
	}
	return Route{Trackers: trackers}, nil
}

package nodepost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

const journalVersion = 2

type Kind string

const (
	Mint                Kind = "mint"
	AutomaticWithdrawal Kind = "automatic_withdrawal"
	ManualWithdrawal    Kind = "manual_withdrawal"
	LegacyDelivery      Kind = "legacy_delivery"
	postingOnly         Kind = "posting"
)

type Stage string

const (
	StageIntent  Stage = "intent"
	StageSigned  Stage = "signed"
	StageSettled Stage = "settled"
)

// Intent records a wallet reference and its reservation before signing.
type Intent struct {
	Names     []string `json:"names"`
	Topics    []string `json:"topics"`
	Outpoints []string `json:"outpoints,omitempty"`
	Selection string   `json:"selection,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	Reference string   `json:"reference"`
	Reserved  []string `json:"reserved,omitempty"`
}

// Tracker records delivery progress. Delivered trackers are retained while
// a candidate can still be replaced, so they can receive the winner.
type Tracker struct {
	URL       string   `json:"url"`
	Topics    []string `json:"topics"`
	Delivered bool     `json:"delivered"`
}

// Entry is a snapshot of one advert action and its delivery progress.
type Entry struct {
	Key            string         `json:"key"`
	Kind           Kind           `json:"kind"`
	Stage          Stage          `json:"stage"`
	Legacy         *LegacyPayload `json:"legacy,omitempty"`
	Intent         *Intent        `json:"intent,omitempty"`
	AbortPending   bool           `json:"abort_pending"`
	Started        uint32         `json:"started,omitempty"`
	Original       Candidate      `json:"original,omitzero"`
	Replacement    *Candidate     `json:"replacement,omitempty"`
	Outcome        string         `json:"outcome,omitempty"`
	ReadbackFailed bool           `json:"readback_failed,omitempty"`
	LocalAdmitted  bool           `json:"local_admitted"`
	Trackers       []Tracker      `json:"trackers,omitempty"`
	FirstSeen      time.Time      `json:"first_seen,omitzero"`
	Checksum       string         `json:"checksum,omitempty"`
}

func postingRecord(key string, started uint32, original Candidate) record {
	return record{Key: key, Kind: postingOnly, Stage: StageSigned, Started: started, Original: original}
}

func (i Intent) valid(kind Kind) bool {
	if i.Reference == "" || len(i.Reference) > maxReferenceBytes ||
		!uniqueStrings(i.Names) || !validTopics(i.Topics) ||
		!validOutpoints(i.Reserved) || !validOutpoints(i.Outpoints) {
		return false
	}
	switch kind {
	case Mint:
		return len(i.Reserved) == 1 && len(i.Outpoints) == 0 && i.Selection == "" && i.Parent == ""
	case AutomaticWithdrawal:
		return i.Selection == "" && (i.Parent == "" || validKey(i.Parent) && len(i.Outpoints) > 0)
	case ManualWithdrawal:
		return i.Selection != "" && len(i.Outpoints) != 0 && (i.Parent == "" || validKey(i.Parent)) &&
			!slices.ContainsFunc(i.Outpoints, func(outpoint string) bool { return !slices.Contains(i.Reserved, outpoint) })
	}
	return false
}

// Withdrawal reports an automatic or manual withdrawal, or a v3.10.1 import
// that withdraws adverts. A withdrawal is admitted locally and sent to
// trackers only once it has settled as ours.
func (e Entry) Withdrawal() bool {
	return e.Kind == AutomaticWithdrawal || e.Kind == ManualWithdrawal ||
		e.Kind == LegacyDelivery && e.Legacy != nil && !e.Legacy.Mint && len(e.Legacy.Names) != 0
}

// SettledAsOurs reports an entry whose chain outcome is one of its own
// candidates. An import's outcome is its own txid; a withdrawal import has
// settled as ours only once a proof showed that txid mined.
func (e Entry) SettledAsOurs() bool {
	if e.Kind == LegacyDelivery {
		return e.Withdrawal() && e.Legacy.Settled == e.Outcome
	}
	return e.Stage == StageSettled &&
		(e.Outcome == e.Original.TxID || e.Replacement != nil && e.Outcome == e.Replacement.TxID)
}

// Lost reports a withdrawal of named advert outputs that settled to a spend
// that isn't ours. It changed no store, so its advert inputs stay listed, and
// the wallet keeps them unspendable (the toolbox never restores the inputs of
// a failed action). The entry stays journaled: it keeps covering its names, so
// no reconciliation retries those outputs, and doctor names each one.
func (e Entry) Lost() bool {
	if e.Kind == LegacyDelivery {
		return e.Withdrawal() && e.Legacy.Settled != "" && !e.SettledAsOurs()
	}
	return e.Withdrawal() && e.Stage == StageSettled && !e.SettledAsOurs() &&
		e.Intent != nil && len(e.Intent.Outpoints) != 0
}

// lostOutpoints names the advert outputs a lost withdrawal left in place.
func (e Entry) lostOutpoints() []string {
	if e.Kind == LegacyDelivery {
		_, adverts := e.Legacy.spends()
		return adverts
	}
	return e.Intent.Outpoints
}

// awaitsLegacySettlement reports a withdrawal import whose txid no proof has
// shown mined yet and no competing spend has settled.
func (e Entry) awaitsLegacySettlement() bool {
	return e.Kind == LegacyDelivery && e.Withdrawal() && e.Legacy.Settled == ""
}

func uniqueStrings(items []string) bool {
	if len(items) == 0 {
		return false
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) != item || item == "" || seen[item] {
			return false
		}
		seen[item] = true
	}
	return true
}

func validOutpoints(outpoints []string) bool {
	if len(outpoints) == 0 {
		return true
	}
	if !uniqueStrings(outpoints) {
		return false
	}
	for _, value := range outpoints {
		op, err := transaction.OutpointFromString(value)
		if err != nil || op.String() != value {
			return false
		}
	}
	return true
}

func validTopics(topics []string) bool {
	return uniqueStrings(topics) && !slices.ContainsFunc(topics, func(topic string) bool {
		return topic != "tm_ship" && topic != "tm_slap"
	})
}

func (e Entry) valid() bool {
	if !validKey(e.Key) {
		return false
	}
	if e.Kind == LegacyDelivery {
		return e.validLegacy()
	}
	if e.Legacy != nil {
		return false
	}
	if e.Kind == postingOnly {
		return e.Intent == nil && e.Stage == StageSigned && e.Outcome == "" && !e.AbortPending &&
			!e.LocalAdmitted && len(e.Trackers) == 0 && e.FirstSeen.IsZero() && e.validCandidates()
	}
	if e.Intent == nil || !e.Intent.valid(e.Kind) || e.FirstSeen.IsZero() {
		return false
	}
	urls := make(map[string]bool, len(e.Trackers))
	for _, tracker := range e.Trackers {
		if tracker.URL == "" || strings.TrimSpace(tracker.URL) != tracker.URL || urls[tracker.URL] ||
			!validTopics(tracker.Topics) || tracker.Delivered && !e.LocalAdmitted {
			return false
		}
		urls[tracker.URL] = true
		for _, topic := range tracker.Topics {
			if !slices.Contains(e.Intent.Topics, topic) {
				return false
			}
		}
	}

	switch e.Stage {
	case StageIntent:
		o := e.Original
		return o.TxID == "" && o.Reference == "" && len(o.Funding) == 0 && len(o.Signed) == 0 &&
			len(o.Change) == 0 && e.Started == 0 &&
			e.Replacement == nil && e.Outcome == "" && !e.ReadbackFailed && !e.LocalAdmitted
	case StageSigned, StageSettled:
		if e.AbortPending || !e.validCandidates() || e.Intent.Reference != e.Original.Reference ||
			(e.Stage == StageSigned && e.Outcome != "") ||
			(e.Stage == StageSettled && (!validTxID(e.Outcome) || e.ReadbackFailed)) {
			return false
		}
		if len(e.Intent.Reserved) != 0 && !slices.Equal(e.Intent.Reserved, e.Original.Funding) {
			return false
		}
		for _, named := range e.Intent.Outpoints {
			if !slices.Contains(e.Original.Funding, named) {
				return false
			}
		}
		return true
	}
	return false
}

func validTxID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 32 && id == strings.ToLower(id)
}

func (e Entry) validCandidates() bool {
	o := e.Original
	if e.Started == 0 || len(o.Change) == 0 || !o.valid() {
		return false
	}
	r := e.Replacement
	return r == nil || (len(r.Change) != 0 && r.valid() && r.TxID != o.TxID && r.Reference != o.Reference &&
		len(r.Funding) == 1 && len(o.Funding) == 1 && r.Funding[0] == o.Funding[0])
}

func (e Entry) fundedBy() []string {
	if e.Kind == LegacyDelivery {
		inputs, _ := e.Legacy.spends()
		return inputs
	}
	if e.Stage == StageIntent {
		return append(slices.Clone(e.Intent.Reserved), e.Intent.Outpoints...)
	}
	return e.Original.Funding
}

func (j journal) valid() bool {
	if j.Version != journalVersion || j.Entries == nil || len(j.Entries) > EntryCap+legacyEntryCap ||
		!j.receiptsValid() || !j.publishedValid() {
		return false
	}
	keys := make(map[string]bool, len(j.Entries))
	coins := make(map[string]string)
	txids := make(map[string]bool)
	references := make(map[string]bool)
	postingCount, legacyCount := 0, 0
	for _, item := range j.Entries {
		if !item.valid() || keys[item.Key] {
			return false
		}
		keys[item.Key] = true
		if item.Kind == LegacyDelivery {
			if txids[item.Outcome] {
				return false
			}
			txids[item.Outcome] = true
			legacyCount++
			continue
		}
		postingCount++
		if item.Stage != StageSettled {
			for _, coin := range item.fundedBy() {
				if owner := coins[coin]; owner != "" && owner != item.Key {
					return false
				}
				coins[coin] = item.Key
			}
		}
		if item.Stage == StageIntent {
			if references[item.Intent.Reference] {
				return false
			}
			references[item.Intent.Reference] = true
			continue
		}
		for _, c := range []*Candidate{&item.Original, item.Replacement} {
			if c == nil {
				continue
			}
			if txids[c.TxID] || references[c.Reference] {
				return false
			}
			txids[c.TxID], references[c.Reference] = true, true
		}
	}
	return postingCount <= EntryCap && legacyCount <= legacyEntryCap
}

func (e Entry) checksum() string {
	e.Checksum = ""
	payload, _ := json.Marshal(e)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (j journal) encode() ([]byte, error) {
	j.Entries = slices.Clone(j.Entries)
	for i := range j.Entries {
		j.Entries[i].Checksum = j.Entries[i].checksum()
	}
	return json.Marshal(j)
}

// The checksum uses the typed representation. Check presence separately for
// required flags so removing a flag with value false cannot preserve validity.
func (j journal) integrityValid(data []byte) bool {
	type changeFields struct {
		Index *uint32 `json:"index"`
	}
	type candidateFields struct {
		Change []changeFields `json:"change"`
	}
	var required struct {
		Entries []struct {
			Original      *candidateFields `json:"original"`
			Replacement   *candidateFields `json:"replacement"`
			Started       json.RawMessage  `json:"started"`
			AbortPending  *bool            `json:"abort_pending"`
			LocalAdmitted *bool            `json:"local_admitted"`
			Trackers      []struct {
				Delivered *bool `json:"delivered"`
			} `json:"trackers"`
		} `json:"entries"`
		Receipts []struct {
			Fee *uint64 `json:"fee_satoshis"`
		} `json:"receipts"`
	}
	if json.Unmarshal(data, &required) != nil || len(required.Entries) != len(j.Entries) ||
		len(required.Receipts) != len(j.Receipts) {
		return false
	}
	for _, receipt := range required.Receipts {
		if receipt.Fee == nil {
			return false
		}
	}
	for i, flags := range required.Entries {
		entry := j.Entries[i]
		withoutCandidate := entry.Stage == StageIntent || entry.Kind == LegacyDelivery
		if flags.AbortPending == nil || flags.LocalAdmitted == nil || entry.Checksum != entry.checksum() ||
			withoutCandidate != (flags.Original == nil) || withoutCandidate != (flags.Started == nil) {
			return false
		}
		for _, candidate := range []*candidateFields{flags.Original, flags.Replacement} {
			if candidate != nil && slices.ContainsFunc(candidate.Change, func(change changeFields) bool { return change.Index == nil }) {
				return false
			}
		}
		for _, tracker := range flags.Trackers {
			if tracker.Delivered == nil {
				return false
			}
		}
	}
	return true
}

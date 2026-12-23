package nodepost

import (
	"slices"
	"strings"
	"time"
)

// Entries returns an independent snapshot, including intents and settled
// entries that still need admission or delivery.
func (p *Poster) Entries() ([]Entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, err := p.load()
	return j.Entries, err
}

// Reserve saves the exact wallet reference before signing. On ErrDurability
// the write may already be visible and the caller must leave the action held.
func (p *Poster) Reserve(key string, kind Kind, intent Intent, trackers []Tracker, now time.Time) error {
	return p.update(func(j *journal) error {
		if slices.ContainsFunc(j.Entries, func(e record) bool { return e.Key == key }) {
			return ErrPending
		}
		e := Entry{
			Key: key, Kind: kind, Stage: StageIntent, Intent: &intent,
			Trackers: trackers, FirstSeen: now.UTC(),
		}
		if !e.valid() {
			return ErrInput
		}
		if intent.Parent != "" && !validWithdrawalParent(j.Entries, intent) {
			return ErrPending
		}
		j.Entries = append(j.Entries, e)
		j.Receipts = recentReceipts(j.Receipts, now)
		if kind == ManualWithdrawal && !j.manualFits(manualByteCap-manualHeadroom) {
			return ErrNotWritten
		}
		return nil
	})
}

// MarkAbort records that signing or posting will never be resumed for this
// intent. The reservation stays held until the wallet confirms the abort.
func (p *Poster) MarkAbort(key, reference string) error {
	return p.updateIntent(key, reference, func(j *journal, i int) {
		j.Entries[i].AbortPending = true
	})
}

// ConfirmAbort releases an intent after positive wallet confirmation for the
// exact reference. A restored pre-abort intent can be released this way too.
func (p *Poster) ConfirmAbort(key, reference string) error {
	return p.updateIntent(key, reference, func(j *journal, i int) {
		j.Entries = slices.Delete(j.Entries, i, i+1)
	})
}

func (p *Poster) updateIntent(key, reference string, change func(*journal, int)) error {
	return p.update(func(j *journal) error {
		i := slices.IndexFunc(j.Entries, func(e record) bool { return e.Key == key })
		if i < 0 || j.Entries[i].Stage != StageIntent || j.Entries[i].Intent.Reference != reference {
			return ErrPending
		}
		change(j, i)
		return nil
	})
}

func (p *Poster) update(change func(*journal) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	lock, err := lockJournal(p.dir)
	if err != nil {
		return ErrNotWritten
	}
	defer lock.Close()
	j, err := p.load()
	if err != nil {
		return err
	}
	if err := change(&j); err != nil {
		return err
	}
	if !j.valid() {
		return ErrPending
	}
	if !journalFits(j) {
		return ErrNotWritten
	}
	return p.persist(j)
}

// Journaled is safe to call from the overlay broadcaster during admission.
func (p *Poster) Journaled(txid string) bool {
	ids := p.advertIDs.Load()
	return ids != nil && (*ids)[txid]
}

func (p *Poster) rememberAdverts(j journal) {
	ids := make(map[string]bool)
	for _, entry := range j.Entries {
		if entry.Original.TxID != "" {
			ids[entry.Original.TxID] = true
		}
		if entry.Replacement != nil {
			ids[entry.Replacement.TxID] = true
		}
		if entry.Kind == LegacyDelivery {
			ids[entry.Outcome] = true
		}
	}
	p.advertIDs.Store(&ids)
}

func validWithdrawalParent(entries []record, intent Intent) bool {
	for _, parent := range entries {
		if parent.Key == intent.Parent && parent.AdvertMint() && parent.Stage == StageSettled &&
			(parent.Kind == LegacyDelivery || parent.Outcome == parent.Original.TxID || parent.Replacement != nil && parent.Outcome == parent.Replacement.TxID) &&
			!slices.ContainsFunc(intent.Names, func(name string) bool { return !slices.Contains(parent.AdvertNames(), name) }) {
			return !slices.ContainsFunc(intent.Outpoints, func(outpoint string) bool {
				return !strings.HasPrefix(outpoint, parent.Outcome+".")
			})
		}
	}
	return false
}

// recordWithdrawal never deletes, holds or trims the publication of the
// parent: admission and delivery use the signed mint as minted. Only the
// names the parent covers are trimmed, because the withdrawal now covers the
// withdrawn names until it is removed, so a later removal of another name can
// build its own withdrawal. A withdrawal of every name leaves the names as
// they are, since an entry always lists at least one.
func (j *journal) recordWithdrawal(intent Intent) {
	i := slices.IndexFunc(j.Entries, func(e record) bool { return e.Key == intent.Parent })
	parent := &j.Entries[i]
	remaining := slices.DeleteFunc(slices.Clone(parent.AdvertNames()), func(name string) bool {
		return slices.Contains(intent.Names, name)
	})
	if len(remaining) == 0 {
		return
	}
	if parent.Kind == LegacyDelivery {
		parent.Legacy.Names = remaining
	} else {
		parent.Intent.Names = remaining
	}
}

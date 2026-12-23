package nodepost

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"time"
)

// ErrNotAdmitted is wrapped by a Send error that means the tracker answered
// but did not admit the advert. When the delivery window ends on such an
// error, the tracker's host is remembered in memory for doctor.
var ErrNotAdmitted = errors.New("tracker did not admit the advertisement")

// Delivery supplies the local overlay and tracker writes. Retire is called
// before admitting a replacement winner and must be safe to repeat.
type Delivery struct {
	Accept  func(Entry) bool
	Admit   func(context.Context, Entry, Candidate) error
	Send    func(context.Context, Entry, Candidate, Tracker) error
	Retire  func(context.Context, Entry, Candidate) error
	Expired func(Entry, Tracker)
}

// RetryDelivery advances admission and delivery independently of chain
// posting. Only a failing remote tracker is eligible for expiry.
func (p *Poster) RetryDelivery(ctx context.Context, now time.Time, expiry time.Duration, delivery Delivery) error {
	p.workMu.Lock()
	defer p.workMu.Unlock()
	entries, err := p.Entries()
	if err != nil {
		return err
	}
	var retryErr error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Kind == postingOnly || entry.Stage == StageIntent ||
			entry.LegacyNamesUnavailable() || entry.Kind == LegacyDelivery && p.legacyBlocked.Load() ||
			entry.Stage == StageSigned && entry.Replacement != nil ||
			// A withdrawal publishes only once it has settled as ours; a lost
			// one changed no store and stays to keep covering its outputs.
			entry.Withdrawal() && (entry.Stage != StageSettled || entry.Lost()) ||
			// A v3.10.1 withdrawal publishes only once its own txid is mined.
			entry.Kind == LegacyDelivery && entry.Withdrawal() && !entry.SettledAsOurs() ||
			delivery.Accept != nil && !delivery.Accept(entry) ||
			// The parent finishes first; its removal hands off the trackers
			// and clears Parent (a v3.10.1 import's derived link ends with
			// it). A withdrawal whose parent is missing without that
			// hand-off came from an incomplete restore and is held.
			parentKey(entries, entry) != "" {
			continue
		}
		if err := p.deliverEntry(ctx, entry, now, expiry, delivery); err != nil {
			retryErr = errors.Join(retryErr, err)
			if errors.Is(err, ErrDurability) || errors.Is(err, ErrNotWritten) {
				break
			}
		}
	}
	return retryErr
}

func (p *Poster) deliverEntry(ctx context.Context, entry Entry, now time.Time, expiry time.Duration, delivery Delivery) error {
	winner, err := prepareDelivery(ctx, entry, delivery)
	if err != nil {
		return err
	}
	if !entry.LocalAdmitted {
		if winner.TxID != "" {
			if delivery.Admit == nil {
				return ErrInput
			}
			if err := delivery.Admit(ctx, entry, winner); err != nil {
				return err
			}
		} else {
			// The confirmed spender was not one of our candidates.
			entry.Trackers = nil
		}
		entry.LocalAdmitted = true
		if entry.Withdrawal() {
			// Delivery could not start before settlement; its window starts now.
			entry.FirstSeen = now.UTC()
		}
		if entry.Legacy != nil {
			entry.Legacy.LocalTopics = slices.Clone(entry.Legacy.Topics)
		}
		if err := p.saveDelivery(entry, false, Candidate{}, now); err != nil {
			return err
		}
	}

	var result error
	for k := 0; k < len(entry.Trackers); {
		tracker := entry.Trackers[k]
		if tracker.Delivered {
			k++
			continue
		}
		if delivery.Send == nil {
			return ErrInput
		}
		err := delivery.Send(ctx, entry, winner, tracker)
		if err != nil && (ctx.Err() != nil || now.Sub(entry.FirstSeen) < expiry) {
			result = errors.Join(result, err)
			k++
			continue
		}
		if err != nil {
			entry.Trackers = slices.Delete(entry.Trackers, k, k+1)
			if errors.Is(err, ErrNotAdmitted) {
				p.setNotAdmitted(tracker.URL, true)
			}
		} else {
			entry.Trackers[k].Delivered = true
			p.setNotAdmitted(tracker.URL, false)
			k++
		}
		if err := p.saveDelivery(entry, false, Candidate{}, now); err != nil {
			return err
		}
		if err != nil && delivery.Expired != nil {
			delivery.Expired(entry, tracker)
		}
	}
	if entry.Stage == StageSettled && !slices.ContainsFunc(entry.Trackers, func(t Tracker) bool { return !t.Delivered }) {
		return p.saveDelivery(entry, true, winner, now)
	}
	return result
}

func (p *Poster) saveDelivery(entry Entry, remove bool, winner Candidate, now time.Time) error {
	return p.update(func(j *journal) error {
		i := slices.IndexFunc(j.Entries, func(e record) bool { return e.Key == entry.Key })
		if i < 0 {
			return ErrPending
		}
		if remove {
			if entry.Kind == ManualWithdrawal && winner.TxID != "" {
				if err := j.completeManual(entry, winner, now); err != nil {
					return err
				}
			}
			// One write: either the parent with untouched withdrawals, or
			// no parent, handed-off withdrawals and the record of who took it.
			if entry.AdvertMint() && winner.TxID != "" {
				j.recordPublished(j.Entries[i], winner)
			}
			j.handOff(j.Entries[i], now)
			j.Entries = slices.Delete(j.Entries, i, i+1)
		} else {
			j.Entries[i] = entry
		}
		return nil
	})
}

func prepareDelivery(ctx context.Context, entry Entry, delivery Delivery) (Candidate, error) {
	if entry.Kind == LegacyDelivery {
		return Candidate{TxID: entry.Outcome, Signed: entry.Legacy.Beef}, nil
	}
	if entry.Stage == StageSigned {
		return entry.Original, nil
	}
	var winner Candidate
	for _, candidate := range []*Candidate{&entry.Original, entry.Replacement} {
		if candidate == nil {
			continue
		}
		if candidate.TxID == entry.Outcome {
			winner = *candidate
		} else if !entry.LocalAdmitted {
			if delivery.Retire == nil {
				return Candidate{}, ErrInput
			}
			if err := delivery.Retire(ctx, entry, *candidate); err != nil {
				return Candidate{}, err
			}
		}
	}
	return winner, nil
}

// trackerHost is the host a doctor row names for a tracker URL, or "".
func trackerHost(tracker string) string {
	u, err := url.Parse(tracker)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func (p *Poster) setNotAdmitted(tracker string, dropped bool) {
	host := trackerHost(tracker)
	if host == "" {
		return
	}
	p.notAdmittedMu.Lock()
	defer p.notAdmittedMu.Unlock()
	if !dropped {
		delete(p.notAdmitted, host)
		return
	}
	if p.notAdmitted == nil {
		p.notAdmitted = make(map[string]bool)
	}
	p.notAdmitted[host] = true
}

// notAdmittedHosts lists the remembered hosts in sorted order.
func (p *Poster) notAdmittedHosts() []string {
	p.notAdmittedMu.Lock()
	defer p.notAdmittedMu.Unlock()
	hosts := make([]string, 0, len(p.notAdmitted))
	for host := range p.notAdmitted {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	return hosts
}

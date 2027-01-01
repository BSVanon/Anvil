package sitewatch

import (
	"context"
	"errors"
	"maps"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
)

const versionHistorySize = 64

type versionDetails struct {
	tip, outpoint  string
	seq            int
	history        map[string]struct{}
	nextHistorySeq int
}

// ContentHistory returns the content outpoints from the site's last 64
// sequences and whether the history read is complete for the current tip.
func (r *Runner) ContentHistory(name string) (map[string]struct{}, bool) {
	for _, site := range r.view.Load().versions {
		if site.Name == name && site.read.available {
			details := (*r.details.Load())[name]
			return maps.Clone(details.history), details.historyComplete()
		}
	}
	return nil, false
}

func (d versionDetails) historyComplete() bool {
	return d.history != nil && d.nextHistorySeq < max(0, d.seq-versionHistorySize+1)
}

type versionRead struct {
	site        Version
	location    content.VersionLocation
	trackerCode doctor.Code
}

func (r *Runner) readLatest(ctx, parent context.Context, budget *passBudget, sites []Version) bool {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	results := make(chan versionRead, len(sites))
	pending := make(map[string]Version, len(sites))
	complete := true
	for _, site := range sites {
		if budget.take(ctx) && r.startRead(ctx, r.latestInFlight[site.Name], site, -1, results) {
			pending[site.Name] = site
		} else {
			complete = false
			r.observeVersion(parent, versionRead{site: site})
		}
	}
	accept := func(read versionRead) {
		delete(pending, read.site.Name)
		r.observeVersion(parent, read)
	}
	for len(pending) != 0 && ctx.Err() == nil {
		select {
		case read := <-results:
			accept(read)
		case <-ctx.Done():
		}
	}
	// Keep replies already queued, even when applying an earlier reply took
	// the pass past its deadline. A pinned call cannot enqueue a late reply.
	for len(results) != 0 {
		accept(<-results)
	}
	for _, site := range pending {
		r.observeVersion(parent, versionRead{site: site})
	}
	return complete && len(pending) == 0
}

func (r *Runner) observeVersion(parent context.Context, read versionRead) {
	site, location := read.site, read.location
	if location.ContentOutpoint == "" {
		_ = r.observeForPass(site.Name, Latest{Unavailable: read.trackerCode})
		return
	}

	details := (*r.details.Load())[site.Name]
	if details.tip != location.Outpoint || details.outpoint != location.ContentOutpoint || details.seq != location.Seq {
		r.publishDetails(site.Name, versionDetails{tip: location.Outpoint, outpoint: location.ContentOutpoint, seq: location.Seq,
			history: map[string]struct{}{location.ContentOutpoint: {}}, nextHistorySeq: location.Seq - 1})
	}
	if err := r.observeForPass(site.Name, Latest{Outpoint: location.ContentOutpoint, Seq: location.Seq, Pending: location.Pending}); err != nil {
		r.cfg.Logger.Warn("sitewatch state_unwritten")
		r.deliverUnwritten(parent, site)
	}
}

func (r *Runner) readHistory(ctx context.Context, budget *passBudget, site Version, details versionDetails) versionDetails {
	// History callers can still read the previous snapshot.
	details.history = maps.Clone(details.history)
	for !details.historyComplete() && budget.take(ctx) {
		historical := r.historyRead(ctx, site, details.nextHistorySeq)
		if historical.location.ContentOutpoint == "" {
			break
		}
		details.history[historical.location.ContentOutpoint] = struct{}{}
		details.nextHistorySeq--
	}
	return details
}

func (r *Runner) historyRead(ctx context.Context, site Version, seq int) versionRead {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	result := make(chan versionRead, 1)
	if r.startRead(ctx, r.historyInFlight, site, seq, result) {
		select {
		case read := <-result:
			return read
		case <-ctx.Done():
		}
	}
	return versionRead{}
}

// The provider owns the slot until it returns. The recipient's buffer holds
// one reply per started read, so a provider can exit even after the pass ends.
func (r *Runner) startRead(ctx context.Context, slot chan struct{}, site Version, seq int, results chan<- versionRead) bool {
	resolve := r.cfg.Resolve
	if resolve == nil || ctx.Err() != nil {
		return false
	}
	select {
	case slot <- struct{}{}:
	default:
		return false
	}
	go func() {
		location, err := resolve(ctx, site.Origin, seq)
		<-slot
		if ctx.Err() != nil {
			return
		}
		read := versionRead{site: site}
		switch {
		case err == nil:
			read.location = location
		case errors.Is(err, content.ErrNotTracked):
			read.trackerCode = "not_tracked"
		default:
			read.trackerCode = "tracker_error"
		}
		results <- read
	}()
	return true
}

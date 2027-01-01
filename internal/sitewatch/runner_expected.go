package sitewatch

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/ordtrack"
)

type expectedRunner struct {
	sites   map[string]*sitePublication
	cache   expectedCache
	history historyCache
	bytes   byteBudget
}

func newExpectedRunner(names []string) *expectedRunner {
	e := &expectedRunner{
		sites: make(map[string]*sitePublication, len(names)),
		cache: expectedCache{facts: factCache[contentKey, contentFact]{limit: 8192, weightLimit: 64 << 20}},
		history: historyCache{pinned: make(map[linkKey]pinnedLink), sites: make(map[string]*historySet),
			lru: factCache[linkKey, ordtrack.WatchedLink]{limit: 2048}},
	}
	for _, name := range names {
		site := &sitePublication{slot: make(chan struct{}, 1)}
		site.value.Store(&siteView{config: part[doctor.Code]{value: "not_observed"}})
		e.sites[name] = site
	}
	return e
}

// evaluateExpected starts the per-site workers as the latest reads arrive.
// Pass joins them after the advisory history.
func (r *Runner) evaluateExpected(ctx, parent context.Context, budget *passBudget, work *sync.WaitGroup) bool {
	e := r.expected
	passes := make(map[string]sitePass, len(e.sites))
	for name, site := range e.sites {
		passes[name] = site.begin(ctx)
	}
	pass := &expectedPass{budget: &e.bytes}
	return r.readLatest(ctx, budget, r.view.Load().versions, func(read versionRead) {
		observation, changed, err := r.observeVersion(read)
		if err != nil {
			r.persistVersion(parent, read.site, changed, err)
			return
		}
		tracked := observation.Identity.Content != ""
		if tracked || read.trackerCode == "not_tracked" {
			p := passes[read.site.Name]
			work.Go(func() {
				e.history.mu.Lock()
				accepted := p.observe(observation, tracked, func() { e.history.pinLocked(read.site.Name, nil) })
				e.history.mu.Unlock()
				if accepted && tracked {
					r.evaluateSite(p, pass, read.site, observation.Identity)
				}
			})
		}
		r.persistVersion(parent, read.site, changed, nil)
	})
}

func (r *Runner) evaluateSite(p sitePass, pass *expectedPass, site Version, id Identity) {
	e := r.expected
	w := expectedWork{pass: pass, site: p}
	readConfig := r.cfg.ReadConfig
	if readConfig == nil {
		readConfig = r.cfg.ReadContent
	}
	code := w.configCode(&e.cache, id.Content, r.cfg.ReadContent, readConfig)
	if code != "not_observed" {
		publishPart(p, configPart, code, false, nil)
	}
	if r.cfg.ReadLink == nil || p.site.value.Load().history.value != nil ||
		p.ctx.Err() != nil || !takeSlot(p.site.slot) {
		return
	}
	set, ok := watchedCall(p.ctx, p.site.slot, func(ctx context.Context) (*historySet, bool) {
		set := e.history.walk(ctx, site.Origin, id, r.cfg.ReadLink)
		return set, set != nil
	})
	if ok {
		// Take the history lock before the site lock, as for observation.
		// Pins change only once the fenced publication has committed.
		e.history.mu.Lock()
		defer e.history.mu.Unlock()
		if publishPart(p, historyPart, set, false, nil) {
			e.history.pinLocked(site.Name, set)
		}
	}
}

// Finish this version's write before processing another site's latest result.
// Expected-content workers run independently of the version write.
func (r *Runner) persistVersion(ctx context.Context, prior Version, changed bool, err error) {
	if changed && err == nil {
		err = r.Retry()
	}
	if err != nil {
		r.cfg.Logger.Warn("sitewatch state_unwritten")
		r.deliverUnwritten(ctx, prior)
	}
}

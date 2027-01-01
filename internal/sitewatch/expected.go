package sitewatch

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
)

const (
	expectedReads = 32
	passBytes     = 256 << 20
)

type ReadContent func(context.Context, string) ([]byte, string, error)

type contentFact struct {
	siteMap     gateway.SiteMapView
	config      gateway.ParsedSiteConfig
	digest      [sha256.Size]byte
	size        int
	contentType string
}

type expectedCache struct {
	mu    sync.Mutex
	facts factCache[contentKey, contentFact]
}

type contentKey struct {
	outpoint string
	config   bool
}

type byteBudget struct {
	mu          sync.Mutex
	outstanding int
}

type expectedPass struct {
	budget *byteBudget
	spent  int
}

type expectedWork struct {
	pass  *expectedPass
	site  sitePass
	reads int
}

// Outstanding reservations reduce the allowance of every live pass. The
// charge for a completed read belongs only to the pass that issued it.
func (p *expectedPass) reserve(size int) bool {
	b := p.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if size > passBytes-p.spent-b.outstanding {
		return false
	}
	b.outstanding += size
	return true
}

func (p *expectedPass) settle(reserved, size int) {
	p.budget.mu.Lock()
	defer p.budget.mu.Unlock()
	p.budget.outstanding -= reserved
	p.spent += size
}

func (w *expectedWork) fact(cache *expectedCache, key contentKey, read ReadContent) (contentFact, bool) {
	cache.mu.Lock()
	fact, hit := cache.facts.get(key)
	cache.mu.Unlock()
	if hit {
		return fact, true
	}
	if w.reads == expectedReads || w.site.ctx.Err() != nil || !takeSlot(w.site.site.slot) {
		return contentFact{}, false
	}
	size := gateway.SiteMapMaxBytes
	if key.config {
		size = gateway.SiteConfigMaxBytes
	}
	if !w.pass.reserve(size) {
		<-w.site.site.slot
		return contentFact{}, false
	}
	w.reads++
	return watchedCall(w.site.ctx, w.site.site.slot, func(ctx context.Context) (contentFact, bool) {
		raw, kind, err := read(ctx, key.outpoint)
		charge := len(raw)
		if raw == nil && err != nil {
			charge = size
		}
		w.pass.settle(size, min(size, charge))
		if ctx.Err() != nil {
			return contentFact{}, false
		}
		if len(raw) > size || errors.Is(err, content.ErrInscriptionTooLarge) {
			if key.config {
				return contentFact{config: gateway.OversizeSiteConfig()}, true
			}
			return contentFact{siteMap: gateway.SiteMapView{Present: true}}, true
		}
		if err != nil {
			return contentFact{}, false
		}
		fact := contentFact{digest: sha256.Sum256(raw), size: len(raw), contentType: kind}
		weight := 256
		if key.config {
			fact.config = gateway.ParseSiteConfig(raw)
			weight += min(len(raw), gateway.SiteConfigMaxBytes) * 8
		} else {
			fact.siteMap = gateway.ParseSiteMap(kind, raw)
			if fact.siteMap.Valid {
				weight += len(raw)*4 + len(fact.siteMap.Entries)*128
			}
		}
		cache.mu.Lock()
		cache.facts.put(key, fact, weight)
		cache.mu.Unlock()
		return fact, true
	})
}

func (w *expectedWork) configCode(cache *expectedCache, outpoint string, readMap, readConfig ReadContent) doctor.Code {
	fact, ok := w.fact(cache, contentKey{outpoint: outpoint}, readMap)
	if !ok {
		return "not_observed"
	}
	siteMap := fact.siteMap
	if siteMap.Present && !siteMap.Valid {
		return "map_invalid"
	}
	configPoint, listed := siteMap.ByPath[gateway.SiteConfigMapKey]
	if !listed {
		return "none"
	}
	fact, ok = w.fact(cache, contentKey{outpoint: configPoint, config: true}, readConfig)
	if !ok {
		return "not_observed"
	}
	config := fact.config.Evaluate(siteMap.ByPath)
	switch {
	case len(config.DroppedHeaders) != 0:
		return "header_dropped"
	case !config.Applied:
		return "config_dropped"
	case len(config.Issues) != 0:
		return "config_issue"
	default:
		return "none"
	}
}

func takeSlot(slot chan struct{}) bool {
	select {
	case slot <- struct{}{}:
		return true
	default:
		return false
	}
}

// The provider holds the slot and any reservation until it actually returns.
func watchedCall[T any](ctx context.Context, slot chan struct{}, call func(context.Context) (T, bool)) (T, bool) {
	type reply struct {
		value T
		ok    bool
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	result := make(chan reply, 1)
	go func() {
		value, ok := call(ctx)
		<-slot
		result <- reply{value, ok}
	}()
	select {
	case got := <-result:
		if ctx.Err() == nil {
			return got.value, got.ok
		}
	case <-ctx.Done():
	}
	var zero T
	return zero, false
}

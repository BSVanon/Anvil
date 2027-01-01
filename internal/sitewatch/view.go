package sitewatch

import (
	"context"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/doctor"
)

// Identity names the exact tracker location and its effective content.
type Identity struct {
	Tip, Content string
	Seq          int
}

type Observation struct {
	Identity Identity
	Epoch    uint64
}

type part[T any] struct {
	run   uint64
	value T
}

type siteView struct {
	Observation
	obs      uint64
	config   part[doctor.Code]
	history  part[*historySet]
	gateways map[string]part[doctor.Code]
}

type sitePublication struct {
	mu    sync.Mutex
	value atomic.Pointer[siteView]
	run   uint64
	slot  chan struct{}
}

type sitePass struct {
	site *sitePublication
	ctx  context.Context
	run  uint64
	obs  uint64
}

func (s *sitePublication) begin(ctx context.Context) sitePass {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run++
	return sitePass{site: s, ctx: ctx, run: s.run}
}

func (p *sitePass) observe(observation Observation, tracked bool, releasePins func()) bool {
	s := p.site
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != p.run {
		return false
	}
	current := s.value.Load()
	code := doctor.Code("not_observed")
	if !tracked {
		code = "not_tracked"
	}
	// The zero identity represents both the initial state and an explicit
	// absence, distinguished by the config diagnostic.
	if current.Identity != observation.Identity || (!tracked && current.config.value != code) {
		current = &siteView{Observation: observation, obs: current.obs + 1,
			config: part[doctor.Code]{value: code}}
		if p.ctx.Err() != nil {
			return false
		}
		s.value.Store(current)
		releasePins()
	}
	p.obs = current.obs
	return true
}

// publishPart fences both asynchronous results and the live pass's final
// outcome. A final diagnostic can be sealed by its owner after cancellation.
func publishPart[T any](p sitePass, selectPart func(*siteView) *part[T], value T, final bool, onAccept func()) bool {
	return p.publish(final, func(next *siteView) bool {
		dest := selectPart(next)
		if p.run <= dest.run {
			return false
		}
		*dest = part[T]{run: p.run, value: value}
		if onAccept != nil {
			onAccept()
		}
		return true
	})
}

func (p sitePass) publish(final bool, update func(*siteView) bool) bool {
	s := p.site
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.value.Load()
	if s.run != p.run || current.obs != p.obs || (!final && p.ctx.Err() != nil) {
		return false
	}
	next := *current
	if !update(&next) || (!final && p.ctx.Err() != nil) {
		return false
	}
	s.value.Store(&next)
	return true
}

func (p sitePass) publishGateway(address string, code doctor.Code, final bool) bool {
	return p.publish(final, func(next *siteView) bool {
		if p.run <= next.gateways[address].run {
			return false
		}
		next.gateways = maps.Clone(next.gateways)
		if next.gateways == nil {
			next.gateways = make(map[string]part[doctor.Code])
		}
		next.gateways[address] = part[doctor.Code]{p.run, code}
		return true
	})
}

func configPart(v *siteView) *part[doctor.Code]  { return &v.config }
func historyPart(v *siteView) *part[*historySet] { return &v.history }

func configRow(name string, v *siteView) doctor.Result {
	return doctor.WatchSiteConfig(name, v.config.value, v.Epoch, v.Identity.Seq)
}

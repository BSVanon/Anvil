package goodneighbour

import (
	"sort"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

// Host is the operator-only, bounded view of outbound work for one remote.
type Host struct {
	Host             string `json:"host"`
	OverlaySends     uint64 `json:"overlay_sends"`
	GASPSyncRequests uint64 `json:"gasp_sync_requests"`
	Refusals         uint64 `json:"refusals"`
	SendsLastHour    uint64 `json:"sends_last_hour"`
	RefusalsLastHour uint64 `json:"refusals_last_hour"`
	RefusalPercent   int    `json:"refusal_percent"`
	RefusalAlert     bool   `json:"refusal_alert"`
}

// Snapshot is safe to publish only on authenticated operator surfaces.
type Snapshot struct {
	LimitTripped       bool           `json:"limit_tripped"`
	DuplicateAdverts   uint64         `json:"duplicate_adverts"`
	RefusalAlert       bool           `json:"refusal_alert"`
	Hosts              []Host         `json:"hosts"`
	RepeatedTemplates  []RepeatedLine `json:"repeated_templates"`
	RepeatedSuppressed bool           `json:"repeated_suppressed"`
}

// State keeps bounded good-neighbour diagnostics beside the limiter.
type State struct {
	mu         sync.Mutex
	limiter    *Limiter
	hosts      map[string]Host
	duplicates uint64
	repeats    *RepeatHandler
	now        func() time.Time
	traffic    map[string]*hostTraffic
}

func NewState(limits Limits, repeats *RepeatHandler) *State {
	return newState(limits, repeats, time.Now)
}

func newState(limits Limits, repeats *RepeatHandler, now func() time.Time) *State {
	return &State{
		limiter: newLimiter(limits, now), hosts: make(map[string]Host), repeats: repeats,
		now: now, traffic: make(map[string]*hostTraffic),
	}
}

// AllowAdvert permits one advert mint and records the operator counter.
func (s *State) AllowAdvert() bool {
	return s.AllowAdverts(1)
}

// AllowAdverts records a completed batch. Advertiser integrations should use
// ReserveAdverts and then CommitAdverts or RollbackAdverts around the mint.
func (s *State) AllowAdverts(n int) bool {
	if !s.ReserveAdverts(n) {
		return false
	}
	s.CommitAdverts(n)
	return true
}

// ReserveAdverts atomically holds capacity for an in-flight mint batch.
func (s *State) ReserveAdverts(n int) bool {
	if n <= 0 {
		return true
	}
	s.limiter.mu.Lock()
	s.limiter.mints = advance(s.limiter.mints, s.limiter.now().UTC(), 24*time.Hour)
	if s.limiter.limits.AdvertMintsPerDay > 0 && s.limiter.mints.count+n > s.limiter.limits.AdvertMintsPerDay {
		s.limiter.mints.tripped = true
		s.limiter.mu.Unlock()
		return false
	}
	s.limiter.mints.count += n
	s.limiter.mu.Unlock()
	return true
}

// CommitAdverts counts a successfully minted reserved batch.
func (s *State) CommitAdverts(n int) {
	if n > 0 {
		counters.Mints.Add(uint64(n))
	}
}

// RollbackAdverts releases capacity when the advertiser did not mint.
func (s *State) RollbackAdverts(n int) {
	if n <= 0 {
		return
	}
	s.limiter.mu.Lock()
	s.limiter.mints = advance(s.limiter.mints, s.limiter.now().UTC(), 24*time.Hour)
	s.limiter.mints.count -= n
	if s.limiter.mints.count < 0 {
		s.limiter.mints.count = 0
	}
	s.limiter.mu.Unlock()
}

// AdvertLimitTripped reports only the daily mint limit, independently of the
// push-send limiter used by heartbeat health.
func (s *State) AdvertLimitTripped() bool {
	if s == nil {
		return false
	}
	s.limiter.mu.Lock()
	defer s.limiter.mu.Unlock()
	s.limiter.mints = advance(s.limiter.mints, s.limiter.now().UTC(), 24*time.Hour)
	return s.limiter.mints.tripped
}

// AllowSend records a per-host overlay or GASP request and applies its limit.
func (s *State) AllowSend(host string, gasp bool) bool {
	allowed, _ := s.AllowOverlaySend(host, gasp)
	return allowed
}

// AllowOverlaySend is the single transport-hook entry point for overlay HTTP
// traffic. firstBlocked is true only for the first blocked send in a window.
func (s *State) AllowOverlaySend(host string, gasp bool) (allowed, firstBlocked bool) {
	if !gasp {
		allowed, firstBlocked = s.limiter.allowSend(host)
		if !allowed {
			return false, firstBlocked
		}
	}
	s.mu.Lock()
	key := s.hostKey(host)
	h := s.hosts[key]
	h.Host = key
	if gasp {
		h.GASPSyncRequests++
		counters.GASPRequests.Inc()
	} else {
		h.OverlaySends++
		counters.Outbound.Inc()
	}
	s.recordSendLocked(key)
	s.hosts[key] = h
	s.mu.Unlock()
	return true, false
}

// Refusal records a remote 4xx/5xx response without exposing it publicly.
func (s *State) Refusal(host string) {
	s.RecordOverlayRefusal(host)
}

// RecordOverlayRefusal is called by the shared transport hook for 4xx/5xx.
func (s *State) RecordOverlayRefusal(host string) {
	s.mu.Lock()
	key := s.hostKey(host)
	h := s.hosts[key]
	h.Host = key
	h.Refusals++
	s.recordRefusalLocked(key)
	s.hosts[key] = h
	s.mu.Unlock()
	counters.Refusals.Inc()
}

// SetDuplicateAdverts records the current number of extra live adverts. The
// value is a condition, not a lifetime counter, so doctor clears on repair.
func (s *State) SetDuplicateAdverts(n uint64) { s.mu.Lock(); s.duplicates = n; s.mu.Unlock() }

func (s *State) hostKey(host string) string {
	if _, ok := s.hosts[host]; ok || len(s.hosts) < MaxHosts-1 {
		return host
	}
	return otherHost
}

func (s *State) Tripped() bool { return s != nil && s.limiter.Tripped() }

func (s *State) Snapshot() Snapshot {
	if s == nil {
		return Snapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := Snapshot{LimitTripped: s.limiter.Tripped(), DuplicateAdverts: s.duplicates}
	out.Hosts = make([]Host, 0, len(s.hosts))
	for key, host := range s.hosts {
		host.SendsLastHour, host.RefusalsLastHour = s.trafficTotalsLocked(key)
		if host.SendsLastHour > 0 {
			host.RefusalPercent = int(host.RefusalsLastHour * 100 / host.SendsLastHour)
		}
		host.RefusalAlert = key != otherHost && refusalAlert(host.SendsLastHour, host.RefusalsLastHour, s.limiter.limits.RefusalAlertPercent)
		out.RefusalAlert = out.RefusalAlert || host.RefusalAlert
		out.Hosts = append(out.Hosts, host)
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].Host < out.Hosts[j].Host })
	if s.repeats != nil {
		out.RepeatedTemplates = s.repeats.Top()
		out.RepeatedSuppressed = s.repeats.Suppressed()
	}
	return out
}

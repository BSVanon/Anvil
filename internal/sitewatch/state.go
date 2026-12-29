package sitewatch

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
)

const (
	maxSites    = 16
	maxUnacked  = 16
	maxReceipts = 160
	VersionID   = "watch.site_version"
)

var (
	ErrCapacity        = errors.New("watch state capacity reached")
	ErrWatchState      = errors.New("watch state write failed")
	ErrWatchUnknown    = errors.New("unknown watch site")
	ErrWatchAckStale   = errors.New("watch acknowledgement is stale")
	ErrDeliverySubject = errors.New("unknown watch delivery subject")
)

type FileWriter func(string, []byte, fsutil.WriteOptions) error

type Subject struct{ ID, Key string }

type SiteConfig struct {
	Origin string
	// Subjects adds receipt keys for other checks of this site.
	Subjects []Subject
}

type Config struct {
	Sites    map[string]SiteConfig
	Hold     time.Duration
	Alerting bool
	Now      func() time.Time
	Write    FileWriter
}

type Latest struct {
	Outpoint    string // served content outpoint
	Seq         int
	Unavailable doctor.Code // fixed tracker failure code, if any
}

type siteState struct {
	Origin   string   `json:"origin"`
	LastSeen string   `json:"last_seen"`
	Seq      int      `json:"seq"`
	Epoch    uint64   `json:"epoch"`
	NewSince int64    `json:"new_since"`
	Acked    string   `json:"acked"`
	Unacked  []string `json:"unacked"`
	Expired  bool     `json:"expired"`
}

type stateFile struct {
	Schema    int                  `json:"schema"`
	Sites     map[string]siteState `json:"sites"`
	Delivered map[string]receipt   `json:"delivered"`
}

type Store struct {
	mu                              sync.Mutex
	file                            stateFile
	writtenReceipts                 map[string]receipt
	writtenSites, writtenDeliveries int
	path                            string
	origins                         map[string]string
	owners                          map[string]string
	names                           []string
	now                             func() time.Time
	write                           FileWriter
	hold                            time.Duration
	alerting                        bool

	dirty, unsure                 bool
	pendingState, pendingDelivery map[string]bool
	siteFloor, receiptFloor       int
	unavailable                   map[string]doctor.Code
	view                          atomic.Pointer[readView]
}

// Open loads the watch state for the current configuration. The pass calls Retry
// before collecting new observations.
func Open(dataDir string, cfg Config) (*Store, error) {
	if len(cfg.Sites) > maxSites {
		return nil, ErrCapacity
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Write == nil {
		cfg.Write = fsutil.WriteFileAtomic
	}
	s := &Store{
		path:    filepath.Join(dataDir, "sitewatch", "state.json"),
		origins: make(map[string]string), owners: make(map[string]string),
		now: cfg.Now, write: cfg.Write, hold: cfg.Hold, alerting: cfg.Alerting,
		unavailable:  make(map[string]doctor.Code),
		pendingState: make(map[string]bool), pendingDelivery: make(map[string]bool),
	}
	for name, site := range cfg.Sites {
		s.origins[name] = site.Origin
		if site.Origin != "" {
			s.names = append(s.names, name)
			s.owners[versionSubject(name)] = name
		}
	}
	for name, site := range cfg.Sites {
		for _, subject := range site.Subjects {
			key := subjectKey(subject.ID, subject.Key)
			if key == "" {
				return nil, ErrDeliverySubject
			}
			if owner, exists := s.owners[key]; exists && owner != name {
				return nil, ErrDeliverySubject
			}
			s.owners[key] = name
		}
	}
	slices.Sort(s.names)
	s.load()
	s.publish()
	return s, nil
}

// Observe consumes one tracker answer. An unavailable answer leaves the
// durable state intact. The snapshot is published before any write is tried.
func (s *Store) Observe(name string, latest Latest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	origin := s.origins[name]
	if origin == "" {
		return ErrWatchUnknown
	}
	if latest.Outpoint == "" || latest.Unavailable != "" {
		s.unavailable[name] = latest.Unavailable
		if latest.Unavailable == "" {
			s.unavailable[name] = "tracker_error"
		}
		s.publish()
		return nil
	}
	delete(s.unavailable, name)
	prior, exists := s.file.Sites[name]
	if !exists && max(len(s.file.Sites), s.siteFloor) >= maxSites {
		return ErrCapacity
	}
	now := s.now().Unix()
	next := advance(prior, origin, latest, now)
	s.expire(name, &next, now)
	if next.LastSeen == prior.LastSeen && next.Seq == prior.Seq && next.Expired == prior.Expired {
		s.publish()
		return nil
	}
	s.file.Sites[name] = next
	s.pendingState[name] = true
	s.dirty = true
	s.publish()
	return s.retryLocked()
}

// advance is the version reducer. A change back to a previous outpoint is
// another observation, while a new tip serving the same bytes only updates Seq.
func advance(prior siteState, origin string, latest Latest, now int64) siteState {
	next := prior
	switch {
	case prior.Origin != origin:
		next = siteState{Origin: origin, Acked: latest.Outpoint}
	case prior.LastSeen != latest.Outpoint:
		if prior.LastSeen != "" {
			next.Epoch++
		}
		next.Expired, next.NewSince = false, now
		oldest := prior.Unacked[:min(len(prior.Unacked), maxUnacked-1)]
		if prior.Expired {
			oldest = nil
		}
		next.Unacked = append(slices.Clone(oldest), latest.Outpoint)
	}
	next.LastSeen, next.Seq = latest.Outpoint, latest.Seq
	return next
}

type AckResult struct {
	Acked   bool `json:"acked"`
	Durable bool `json:"durable"`
	Already bool `json:"already,omitempty"`
}

// Ack persists the candidate under the same lock as Observe before exposing it.
func (s *Store) Ack(name, outpoint string) (AckResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.origins[name]; !known {
		return AckResult{}, ErrWatchUnknown
	}
	state := s.file.Sites[name]
	if outpoint == "" || state.LastSeen != outpoint {
		return AckResult{}, ErrWatchAckStale
	}
	if state.Acked == outpoint && len(state.Unacked) == 0 &&
		(state.Epoch != 0 || !s.pendingState[name]) {
		return AckResult{Acked: true, Durable: !s.unsure, Already: true}, nil
	}
	state.Acked, state.Unacked, state.Expired = outpoint, nil, false
	next := s.file
	next.Sites = maps.Clone(next.Sites)
	next.Sites[name] = state
	result := s.persist(next)
	if result == fsutil.NotWritten {
		return AckResult{}, ErrWatchState
	}
	s.publish()
	return AckResult{Acked: true, Durable: result == fsutil.Committed}, nil
}

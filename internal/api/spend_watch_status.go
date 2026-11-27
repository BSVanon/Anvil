package api

import "sync"

// spendWatchStatus holds each spend watch's counter source for GET
// /status, by watch name, as SetSpendWatchStatus registers them.
type spendWatchStatus struct {
	mu      sync.Mutex
	sources map[string]func() map[string]int64
}

// SetSpendWatchStatus registers fn as the counter source of the spend
// watch named name (internal/spendwatch's Watcher.StatusCounters), shown
// in GET /status under "spend_watch", name; a nil fn removes it. With no
// source registered the field is left out, so /status only gains it.
func (s *Server) SetSpendWatchStatus(name string, fn func() map[string]int64) {
	s.spendWatch.mu.Lock()
	defer s.spendWatch.mu.Unlock()
	if fn == nil {
		delete(s.spendWatch.sources, name)
		return
	}
	if s.spendWatch.sources == nil {
		s.spendWatch.sources = make(map[string]func() map[string]int64)
	}
	s.spendWatch.sources[name] = fn
}

// spendWatchCounters reads every registered source, or returns nil with
// none registered.
func (s *Server) spendWatchCounters() map[string]map[string]int64 {
	s.spendWatch.mu.Lock()
	sources := make(map[string]func() map[string]int64, len(s.spendWatch.sources))
	for name, fn := range s.spendWatch.sources {
		sources[name] = fn
	}
	s.spendWatch.mu.Unlock()
	if len(sources) == 0 {
		return nil
	}
	out := make(map[string]map[string]int64, len(sources))
	for name, fn := range sources {
		out[name] = fn()
	}
	return out
}

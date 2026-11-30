package gossip

import (
	"container/list"
	"sync"
	"time"
)

const (
	slashGracePeriod          = 48 * time.Hour
	slashSpamThreshold        = 3
	maxSlashTargets           = 1024
	maxSlashWarningsPerTarget = 16
)

// slashRecord tracks one bounded warning window against a peer.
type slashRecord struct {
	Warnings        []SlashWarningPayload
	FirstWarn       time.Time
	reporters       map[string]struct{}
	hiddenReporters map[string]struct{}
	order           *list.Element
}

// slashTracker accumulates a bounded number of direct warnings per target.
type slashTracker struct {
	mu      sync.Mutex
	records map[string]*slashRecord
	oldest  *list.List
}

func newSlashTracker() *slashTracker {
	return &slashTracker{
		records: make(map[string]*slashRecord),
		oldest:  list.New(),
	}
}

// addWarning records at most one warning from a reporter in each target's
// 48-hour window. It returns true once one reason has three direct reporters.
func (st *slashTracker) addWarning(w SlashWarningPayload) bool {
	return st.addWarningAtVisibility(w, time.Now(), false)
}

func (st *slashTracker) addWarningAt(w SlashWarningPayload, now time.Time) bool {
	return st.addWarningAtVisibility(w, now, false)
}

func (st *slashTracker) addWarningHidden(w SlashWarningPayload) bool {
	return st.addWarningAtVisibility(w, time.Now(), true)
}

func (st *slashTracker) addWarningAtVisibility(w SlashWarningPayload, now time.Time, publicHidden bool) bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	rec := st.records[w.Target]
	if rec != nil && now.Sub(rec.FirstWarn) >= slashGracePeriod {
		rec.Warnings = nil
		rec.reporters = make(map[string]struct{})
		rec.hiddenReporters = make(map[string]struct{})
		rec.FirstWarn = now
		st.oldest.MoveToBack(rec.order)
	}
	if rec == nil {
		if len(st.records) >= maxSlashTargets {
			st.evictOldestLocked()
		}
		rec = &slashRecord{
			FirstWarn:       now,
			reporters:       make(map[string]struct{}),
			hiddenReporters: make(map[string]struct{}),
		}
		rec.order = st.oldest.PushBack(w.Target)
		st.records[w.Target] = rec
	}
	if _, duplicate := rec.reporters[w.Reporter]; duplicate {
		return false
	}
	if len(rec.Warnings) >= maxSlashWarningsPerTarget {
		return false
	}
	rec.reporters[w.Reporter] = struct{}{}
	rec.Warnings = append(rec.Warnings, w)
	if publicHidden {
		rec.hiddenReporters[normalizeIdentity(w.Reporter)] = struct{}{}
	}
	count, reporters := st.countByReason(rec, w.Reason)
	return count >= slashSpamThreshold && reporters >= slashSpamThreshold
}

func (st *slashTracker) hideIdentity(identity string) {
	identity = normalizeIdentity(identity)
	st.mu.Lock()
	defer st.mu.Unlock()
	for target, rec := range st.records {
		for _, warning := range rec.Warnings {
			if normalizeIdentity(target) == identity || normalizeIdentity(warning.Reporter) == identity {
				rec.hiddenReporters[normalizeIdentity(warning.Reporter)] = struct{}{}
			}
		}
	}
}

func (st *slashTracker) evictOldestLocked() {
	oldest := st.oldest.Front()
	if oldest == nil {
		return
	}
	delete(st.records, oldest.Value.(string))
	st.oldest.Remove(oldest)
}

func (st *slashTracker) deleteLocked(target string, rec *slashRecord) {
	delete(st.records, target)
	if rec.order != nil {
		st.oldest.Remove(rec.order)
	}
}

func (st *slashTracker) countByReason(rec *slashRecord, reason SlashReason) (count, reporters int) {
	seen := make(map[string]struct{})
	for _, warning := range rec.Warnings {
		if warning.Reason == reason {
			count++
			seen[warning.Reporter] = struct{}{}
		}
	}
	return count, len(seen)
}

func (st *slashTracker) activeWarnings(target string) []SlashWarningPayload {
	st.mu.Lock()
	defer st.mu.Unlock()

	rec := st.records[target]
	if rec == nil {
		return nil
	}
	if time.Since(rec.FirstWarn) >= slashGracePeriod {
		st.deleteLocked(target, rec)
		return nil
	}
	return append([]SlashWarningPayload(nil), rec.Warnings...)
}

func (st *slashTracker) allActive() map[string][]SlashWarningPayload {
	st.mu.Lock()
	defer st.mu.Unlock()

	now := time.Now()
	result := make(map[string][]SlashWarningPayload)
	for target, rec := range st.records {
		if now.Sub(rec.FirstWarn) >= slashGracePeriod {
			st.deleteLocked(target, rec)
			continue
		}
		if len(rec.Warnings) > 0 {
			result[target] = append([]SlashWarningPayload(nil), rec.Warnings...)
		}
	}
	return result
}

func (st *slashTracker) allActivePublic() map[string][]SlashWarningPayload {
	st.mu.Lock()
	defer st.mu.Unlock()

	now := time.Now()
	result := make(map[string][]SlashWarningPayload)
	for target, rec := range st.records {
		if now.Sub(rec.FirstWarn) >= slashGracePeriod {
			st.deleteLocked(target, rec)
			continue
		}
		for _, warning := range rec.Warnings {
			if _, hidden := rec.hiddenReporters[normalizeIdentity(warning.Reporter)]; !hidden {
				result[target] = append(result[target], warning)
			}
		}
	}
	return result
}

package doctor

import (
	"context"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// CertificateState is the safe structural subset read from the live gateway
// cache. LastError remains untrusted until mapped to RenewalErrorCode.
type CertificateState struct {
	Present   bool
	NotAfter  time.Time
	LastError string
}

// CertificateStateFunc reads one host from the daemon's gateway cache.
type CertificateStateFunc func(context.Context, string) CertificateState

type certEntry struct {
	at      time.Time
	results []Result
}

// CertificateCache coalesces and caches a completed host scan for 60 seconds.
type CertificateCache struct {
	mu      sync.Mutex
	entries map[string]certEntry
	flight  singleflight.Group
}

// NewCertificateCache constructs an empty certificate report cache.
func NewCertificateCache() *CertificateCache {
	return &CertificateCache{entries: make(map[string]certEntry)}
}

func (cache *CertificateCache) results(ctx context.Context, hosts []string, source CertificateStateFunc, now time.Time) []Result {
	if len(hosts) == 0 {
		return []Result{skippedResult("gateway.certificate", CodeNotConfigured)}
	}
	if source == nil {
		results := make([]Result, 0, len(hosts))
		for _, host := range hosts {
			results = append(results, Result{ID: "gateway.certificate", Status: StatusSkipped, Code: CodeUnavailable, Fields: map[string]any{"host": host, "present": false}})
		}
		return results
	}
	if cache == nil {
		cache = NewCertificateCache()
	}
	key := strings.Join(hosts, "\x00")
	cache.mu.Lock()
	entry, found := cache.entries[key]
	if found && now.Sub(entry.at) < time.Minute {
		results := cloneResults(entry.results)
		cache.mu.Unlock()
		return results
	}
	cache.mu.Unlock()
	answer, _, _ := cache.flight.Do(key, func() (any, error) {
		results := make([]Result, 0, len(hosts))
		for _, host := range hosts {
			state := source(ctx, host)
			fields := map[string]any{"host": host, "present": state.Present}
			status, summary := StatusOK, "certificate is present"
			switch {
			case !state.Present:
				status, summary = StatusWarn, "certificate is not present"
			case !state.NotAfter.IsZero():
				fields["not_after"] = state.NotAfter.UTC().Format(time.RFC3339)
				if !state.NotAfter.After(now) {
					status, summary = StatusFail, "certificate has expired"
				}
			}
			if code := RenewalErrorCode(state.LastError); code != "" {
				fields["last_renewal_error"] = code
				if status == StatusOK {
					status, summary = StatusWarn, "the last certificate renewal failed"
				}
			}
			results = append(results, Result{ID: "gateway.certificate", Status: status, Summary: summary, Fields: fields})
		}
		cache.mu.Lock()
		cache.entries[key] = certEntry{at: now, results: cloneResults(results)}
		cache.mu.Unlock()
		return results, nil
	})
	return cloneResults(answer.([]Result))
}

func cloneResults(results []Result) []Result {
	clone := append([]Result(nil), results...)
	for i := range clone {
		if clone[i].Fields == nil {
			continue
		}
		clone[i].Fields = make(map[string]any, len(results[i].Fields))
		for key, value := range results[i].Fields {
			clone[i].Fields[key] = value
		}
	}
	return clone
}

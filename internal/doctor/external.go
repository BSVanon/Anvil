package doctor

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
	"golang.org/x/sync/singleflight"
)

// ProbeFunc performs a bounded HTTP-style availability check. It must not
// return response bodies or raw errors to the report.
type ProbeFunc func(context.Context, string) error

// LatestReleaseFunc returns the latest signed release tag.
type LatestReleaseFunc func(context.Context) (string, error)

type probeEntry struct {
	at      time.Time
	value   string
	success bool
}

// ExternalCache caches both successful and failed probes and coalesces
// concurrent reports.
type ExternalCache struct {
	mu      sync.Mutex
	entries map[string]probeEntry
	flight  singleflight.Group
}

// NewExternalCache constructs an empty external-probe cache.
func NewExternalCache() *ExternalCache {
	return &ExternalCache{entries: make(map[string]probeEntry)}
}

func (cache *ExternalCache) get(ctx context.Context, key string, ttl time.Duration, now time.Time, probe func(context.Context) (string, error)) (string, bool) {
	if cache == nil {
		cache = NewExternalCache()
	}
	cache.mu.Lock()
	entry, found := cache.entries[key]
	if found && now.Sub(entry.at) < ttl {
		cache.mu.Unlock()
		return entry.value, entry.success
	}
	cache.mu.Unlock()
	answer := cache.flight.DoChan(key, func() (any, error) {
		value, err := probe(ctx)
		entry := probeEntry{at: now, value: value, success: err == nil}
		cache.mu.Lock()
		cache.entries[key] = entry
		cache.mu.Unlock()
		return entry, nil
	})
	select {
	case <-ctx.Done():
		return "", false
	case result := <-answer:
		if result.Err != nil {
			return "", false
		}
		entry := result.Val.(probeEntry)
		return entry.value, entry.success
	}
}

func collectExternal(ctx context.Context, inputs Inputs, now time.Time) []Result {
	results := make([]Result, 0, 4+len(inputs.MeshSeeds))
	if inputs.LatestRelease != nil {
		latest, ok := inputs.ExternalCache.get(ctx, "latest_release", 5*time.Minute, now, func(callCtx context.Context) (string, error) {
			return inputs.LatestRelease(callCtx)
		})
		if !ok {
			latest = ""
		}
		var observed *updatepolicy.Observed
		if inputs.UpgradeObservation != nil {
			observed = inputs.UpgradeObservation()
		}
		latest = UpgradeRelease(latest, observed, now, inputs.Version)
		status, summary := StatusWarn, "latest release is unavailable"
		fields := map[string]any{}
		if ok || latest != "" {
			latest = strings.TrimPrefix(latest, "v")
			fields["version"] = latest
			status, summary = StatusOK, "running release is current"
			if versionNewer(latest, inputs.Version) {
				status, summary = StatusWarn, "a newer release is available"
				automatic, eligibleAt := ScheduledUpgrade(ctx, observed, now, inputs.Version, latest, inputs.UpgradePolicyMatch)
				fields["automatic"] = automatic
				if automatic {
					status = StatusOK
				} else {
					fields["advice"] = UpgradeAdvice(false, "")
				}
				if eligibleAt != "" {
					fields["eligible_at"] = eligibleAt
				}
			}
		}
		results = append(results, Result{ID: "version.latest_release", Status: status, Summary: summary, Fields: fields})
	}
	if inputs.ARCEnabled {
		results = append(results, cachedAvailability(ctx, inputs, now, "arc.policy", "arc_policy", inputs.ARCPolicyURL, map[string]any{"enabled": true}))
	} else if inputs.Configured {
		results = append(results, Result{ID: "arc.policy", Status: StatusSkipped, Code: CodeNotApplicable, Fields: map[string]any{"enabled": false}})
	}
	if inputs.ChainInfoURL != "" {
		results = append(results, cachedAvailability(ctx, inputs, now, "whatsonchain.chain_info", "chain_info", inputs.ChainInfoURL, nil))
	}
	if inputs.Probe != nil && inputs.SeedProbeURLs != nil {
		for index, seed := range inputs.MeshSeeds {
			if index == dnsHostLimit {
				break
			}
			urls := inputs.SeedProbeURLs(seed)
			if len(urls) == 0 {
				continue
			}
			endpoint, ok := safeEndpoint(seed)
			if !ok {
				results = append(results, replacementResultForID("mesh.seed", CodeInvalidResult))
				continue
			}
			var result Result
			for _, url := range urls {
				result = cachedAvailability(ctx, inputs, now, "mesh.seed", "mesh_seed:"+url, url, map[string]any{"seed": endpoint})
				if result.Status == StatusOK {
					break
				}
			}
			results = append(results, result)
		}
	}
	return results
}

func cachedAvailability(ctx context.Context, inputs Inputs, now time.Time, id, key, url string, fields map[string]any) Result {
	if inputs.Probe == nil || url == "" {
		return Result{ID: id, Status: StatusSkipped, Code: CodeUnavailable, Fields: fields}
	}
	_, ok := inputs.ExternalCache.get(ctx, key, time.Minute, now, func(callCtx context.Context) (string, error) {
		return "", inputs.Probe(callCtx, url)
	})
	status, summary := StatusOK, "bounded probe succeeded"
	if !ok {
		status, summary = StatusWarn, "bounded probe failed"
	}
	return Result{ID: id, Status: status, Summary: summary, Fields: fields}
}

func collectBSVPeers(ctx context.Context, inputs Inputs, now time.Time) []Result {
	if len(inputs.BSVNodes) == 0 {
		return nil
	}
	hosts := make([]string, 0, min(len(inputs.BSVNodes), dnsHostLimit))
	endpoints := make([]string, 0, cap(hosts))
	for _, node := range inputs.BSVNodes {
		endpoint, ok := safeEndpoint(node)
		if !ok {
			continue
		}
		if host, ok := endpointHost(endpoint); ok {
			hosts = append(hosts, host)
			endpoints = append(endpoints, endpoint)
		}
		if len(hosts) == dnsHostLimit {
			break
		}
	}
	if len(hosts) == 0 {
		return []Result{{ID: "bsv.any_peer", Status: StatusFail, Summary: "no configured BSV peer has a valid host", Fields: map[string]any{"count": 0}}}
	}
	resolver := inputs.Resolver
	if resolver == nil {
		if !netguard.LocalDNSAllowed() {
			return []Result{skippedResult("bsv.any_peer", CodeNotApplicable)}
		}
		resolver = defaultResolver
	}
	records := inputs.DNSCache.resolve(ctx, hosts, resolver, now)
	results := make([]Result, 0, len(records)+1)
	reachable := 0
	for index, record := range records {
		_, failed := addressSet(record)
		status, summary := StatusOK, "BSV peer host resolved"
		if failed {
			status, summary = StatusWarn, "BSV peer host did not resolve"
		} else {
			reachable++
		}
		results = append(results, Result{ID: "bsv.peer", Status: status, Summary: summary, Fields: map[string]any{"host": endpoints[index]}})
	}
	status, summary := StatusOK, "at least one BSV peer host resolved"
	if reachable == 0 {
		status, summary = StatusFail, "no BSV peer host resolved"
	}
	results = append(results, Result{ID: "bsv.any_peer", Status: status, Summary: summary, Fields: map[string]any{"count": reachable}})
	return results
}

func endpointHost(endpoint string) (string, bool) {
	if ip := net.ParseIP(endpoint); ip != nil {
		return ip.String(), true
	}
	if host, _, err := net.SplitHostPort(endpoint); err == nil {
		return safeHost(host)
	}
	return safeHost(endpoint)
}

func replacementResultForID(id string, code Code) Result {
	return Result{ID: id, Status: StatusWarn, Code: code}
}

func versionNewer(candidate, current string) bool {
	left, leftOK := versionParts(candidate)
	right, rightOK := versionParts(current)
	if !leftOK || !rightOK {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return left[index] > right[index]
		}
	}
	return false
}

func versionParts(value string) ([3]int, bool) {
	var result [3]int
	parts := strings.Split(strings.TrimPrefix(value, "v"), ".")
	if len(parts) != len(result) {
		return result, false
	}
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 {
			return result, false
		}
		result[index] = number
	}
	return result, true
}

var defaultResolver DNSResolver = netguard.SystemResolver{}

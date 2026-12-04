package doctor

import (
	"context"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	dnsHostLimit     = 32
	dnsParallelism   = 4
	dnsLookupTimeout = 2 * time.Second
	dnsReportBudget  = 5 * time.Second
	dnsFreshFor      = 60 * time.Second
	dnsStaleFor      = 5 * time.Minute
)

// DNSResolver is implemented by net.Resolver and small deterministic fakes.
type DNSResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
	LookupCNAME(context.Context, string) (string, error)
}

type dnsRecord struct {
	host       string
	a, aaaa    []string
	cname      string
	addressErr bool
	stale      bool
	timedOut   bool
}

type dnsEntry struct {
	at      time.Time
	records []dnsRecord
}

// DNSCache caches a complete host set and coalesces concurrent refreshes.
type DNSCache struct {
	mu      sync.Mutex
	entries map[string]dnsEntry
	flight  singleflight.Group
}

// NewDNSCache constructs an empty 60-second report cache.
func NewDNSCache() *DNSCache { return &DNSCache{entries: make(map[string]dnsEntry)} }

func (cache *DNSCache) resolve(ctx context.Context, hosts []string, resolver DNSResolver, now time.Time) []dnsRecord {
	if cache == nil {
		cache = NewDNSCache()
	}
	key := strings.Join(hosts, "\x00")
	cache.mu.Lock()
	entry, found := cache.entries[key]
	if found && now.Sub(entry.at) < dnsFreshFor {
		records := cloneDNSRecords(entry.records)
		cache.mu.Unlock()
		return records
	}
	cache.mu.Unlock()

	result := cache.flight.DoChan(key, func() (any, error) {
		cache.mu.Lock()
		prior, hadPrior := cache.entries[key]
		cache.mu.Unlock()
		lookupCtx, cancel := context.WithTimeout(ctx, dnsReportBudget)
		defer cancel()
		records := resolveDNSHosts(lookupCtx, hosts, resolver)
		if lookupCtx.Err() != nil {
			for i := range records {
				records[i].timedOut = true
			}
		}
		refreshFailed := false
		for _, record := range records {
			refreshFailed = refreshFailed || record.addressErr
		}
		if refreshFailed && hadPrior && now.Sub(prior.at) <= dnsStaleFor {
			stale := cloneDNSRecords(prior.records)
			for i := range stale {
				stale[i].stale = true
			}
			return stale, nil
		}
		if lookupCtx.Err() == nil {
			cache.mu.Lock()
			cache.entries[key] = dnsEntry{at: now, records: cloneDNSRecords(records)}
			cache.mu.Unlock()
		}
		return records, nil
	})
	select {
	case <-ctx.Done():
		outcome := <-result
		if outcome.Err != nil {
			return failedDNSRecords(hosts, true)
		}
		return cloneDNSRecords(outcome.Val.([]dnsRecord))
	case outcome := <-result:
		if outcome.Err != nil {
			return failedDNSRecords(hosts, false)
		}
		return cloneDNSRecords(outcome.Val.([]dnsRecord))
	}
}

func resolveDNSHosts(ctx context.Context, hosts []string, resolver DNSResolver) []dnsRecord {
	records := make([]dnsRecord, len(hosts))
	sem := make(chan struct{}, dnsParallelism)
	var wg sync.WaitGroup
	for index, host := range hosts {
		wg.Add(1)
		go func(index int, host string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				records[index] = dnsRecord{host: host, addressErr: true}
				return
			}
			records[index] = resolveDNSHost(ctx, host, resolver)
		}(index, host)
	}
	wg.Wait()
	return records
}

func resolveDNSHost(parent context.Context, host string, resolver DNSResolver) dnsRecord {
	record := dnsRecord{host: host}
	type ipAnswer struct {
		items []net.IPAddr
	}
	ipCh := make(chan ipAnswer, 1)
	cnameCh := make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(parent, dnsLookupTimeout)
		defer cancel()
		items, _ := resolver.LookupIPAddr(ctx, host)
		ipCh <- ipAnswer{items: items}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(parent, dnsLookupTimeout)
		defer cancel()
		name, _ := resolver.LookupCNAME(ctx, host)
		cnameCh <- name
	}()
	answer := <-ipCh
	record.addressErr = len(answer.items) == 0
	for _, item := range answer.items {
		if item.IP.To4() != nil {
			record.a = append(record.a, item.IP.String())
		} else if item.IP.To16() != nil {
			record.aaaa = append(record.aaaa, item.IP.String())
		}
	}
	record.cname = strings.TrimSuffix(<-cnameCh, ".")
	sort.Strings(record.a)
	sort.Strings(record.aaaa)
	return record
}

func dnsResults(apiHost string, siteHosts []string, resolver DNSResolver, cache *DNSCache, now time.Time, parent context.Context) []Result {
	hosts, omitted := normalizedHosts(apiHost, siteHosts)
	if len(hosts) == 0 {
		return []Result{skippedResult("dns.resolution", CodeNotConfigured)}
	}
	if resolver == nil {
		if !netguard.LocalDNSAllowed() {
			// net.proxy_mode all: the node never looks a name up locally.
			return []Result{skippedResult("dns.resolution", CodeNotApplicable)}
		}
		resolver = netguard.SystemResolver{}
	}
	ctx, cancel := context.WithTimeout(parent, dnsReportBudget)
	defer cancel()
	records := cache.resolve(ctx, hosts, resolver, now)
	apiAddresses, apiFailed := addressSet(records[0])
	results := make([]Result, 0, len(records)+1)
	for index, record := range records {
		fields := map[string]any{"host": record.host, "a": record.a, "aaaa": record.aaaa}
		if record.cname != "" {
			fields["cname"] = record.cname
		}
		if record.stale {
			fields["stale"] = true
		}
		status, summary := StatusOK, "DNS addresses resolved"
		addresses, failed := addressSet(record)
		if failed {
			fields["matches_api_host"] = nil
			status, summary = StatusWarn, "DNS address lookup failed"
		} else if index == 0 {
			fields["matches_api_host"] = true
		} else if apiFailed {
			fields["matches_api_host"] = nil
			status, summary = StatusWarn, "API host addresses are unavailable"
		} else {
			matches := intersects(apiAddresses, addresses)
			fields["matches_api_host"] = matches
			if !matches {
				status, summary = StatusWarn, "DNS addresses differ from the API host"
			}
		}
		code := Code("")
		if record.timedOut {
			code = CodeTimeout
		}
		results = append(results, Result{ID: "dns.resolution", Status: status, Code: code, Summary: summary, Fields: fields})
	}
	if omitted > 0 {
		results = append(results, Result{ID: "dns.resolution", Status: StatusWarn, Summary: "DNS host limit reached", Fields: map[string]any{"omitted_count": omitted}})
	}
	return results
}

func txtResults(ctx context.Context, siteHosts []string, lookup func(context.Context, string) bool) []Result {
	hosts, _ := normalizedHosts("", siteHosts)
	if len(hosts) == 0 {
		return []Result{skippedResult("gateway.ordfs_txt", CodeNotConfigured)}
	}
	results := make([]Result, len(hosts))
	if lookup == nil {
		for index, host := range hosts {
			results[index] = Result{ID: "gateway.ordfs_txt", Status: StatusSkipped, Code: CodeUnavailable, Fields: map[string]any{"host": host}}
		}
		return results
	}
	sem := make(chan struct{}, dnsParallelism)
	var wg sync.WaitGroup
	for index, host := range hosts {
		wg.Add(1)
		go func(index int, host string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[index] = Result{ID: "gateway.ordfs_txt", Status: StatusWarn, Summary: "ORDFS TXT lookup did not complete", Fields: map[string]any{"host": host}}
				return
			}
			status, summary := StatusOK, "ORDFS TXT record is usable"
			if !lookup(ctx, host) {
				status, summary = StatusWarn, "ORDFS TXT record is unavailable"
			}
			results[index] = Result{ID: "gateway.ordfs_txt", Status: status, Summary: summary, Fields: map[string]any{"host": host}}
		}(index, host)
	}
	wg.Wait()
	return results
}

func normalizedHosts(apiHost string, siteHosts []string) ([]string, int) {
	seen := make(map[string]struct{}, len(siteHosts)+1)
	all := append([]string{apiHost}, siteHosts...)
	result := make([]string, 0, min(len(all), dnsHostLimit))
	omitted := 0
	for _, raw := range all {
		host, ok := safeHost(raw)
		if !ok {
			continue
		}
		if _, duplicate := seen[host]; duplicate {
			continue
		}
		seen[host] = struct{}{}
		if len(result) == dnsHostLimit {
			omitted++
			continue
		}
		result = append(result, host)
	}
	if len(result) > 1 {
		sort.Strings(result[1:])
	}
	return result, omitted
}

func addressSet(record dnsRecord) (map[string]struct{}, bool) {
	set := make(map[string]struct{}, len(record.a)+len(record.aaaa))
	for _, address := range append(append([]string{}, record.a...), record.aaaa...) {
		set[address] = struct{}{}
	}
	return set, record.addressErr || len(set) == 0
}

func intersects(left, right map[string]struct{}) bool {
	for item := range left {
		if _, ok := right[item]; ok {
			return true
		}
	}
	return false
}

func cloneDNSRecords(records []dnsRecord) []dnsRecord {
	clone := append([]dnsRecord(nil), records...)
	for i := range clone {
		clone[i].a = append([]string(nil), clone[i].a...)
		clone[i].aaaa = append([]string(nil), clone[i].aaaa...)
	}
	return clone
}

func failedDNSRecords(hosts []string, timedOut bool) []dnsRecord {
	records := make([]dnsRecord, len(hosts))
	for i, host := range hosts {
		records[i] = dnsRecord{host: host, addressErr: true, timedOut: timedOut}
	}
	return records
}

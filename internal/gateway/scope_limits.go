package gateway

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const siteLimitsFileName = "gateway-site-limits.conf"

// ScopeLimits bounds one breadth-first content-scope walk.
type ScopeLimits struct {
	MaxDepth     int
	MaxOutpoints int
	MaxBytes     int64
}

var defaultScopeLimits = ScopeLimits{MaxDepth: 4, MaxOutpoints: 2000, MaxBytes: 32 << 20}

// SiteScopeLimits is a sparse per-site override. Nil fields inherit the
// corresponding node-wide value.
type SiteScopeLimits struct {
	MaxDepth     *int   `json:"max_depth,omitempty"`
	MaxOutpoints *int   `json:"max_outpoints,omitempty"`
	MaxBytes     *int64 `json:"max_bytes,omitempty"`
}

func (o SiteScopeLimits) Empty() bool {
	return o.MaxDepth == nil && o.MaxOutpoints == nil && o.MaxBytes == nil
}

// ValidateSiteScopeLimits applies the same inclusive bounds as node config.
func ValidateSiteScopeLimits(o SiteScopeLimits) error {
	if o.MaxDepth != nil && (*o.MaxDepth < 1 || *o.MaxDepth > 16) {
		return fmt.Errorf("max_depth must be between 1 and 16")
	}
	if o.MaxOutpoints != nil && (*o.MaxOutpoints < 100 || *o.MaxOutpoints > 200000) {
		return fmt.Errorf("max_outpoints must be between 100 and 200000")
	}
	if o.MaxBytes != nil && (*o.MaxBytes < 1048576 || *o.MaxBytes > 1073741824) {
		return fmt.Errorf("max_bytes must be between 1048576 and 1073741824")
	}
	return nil
}

func (o SiteScopeLimits) effective(base ScopeLimits) ScopeLimits {
	if o.MaxDepth != nil {
		base.MaxDepth = *o.MaxDepth
	}
	if o.MaxOutpoints != nil {
		base.MaxOutpoints = *o.MaxOutpoints
	}
	if o.MaxBytes != nil {
		base.MaxBytes = *o.MaxBytes
	}
	return base
}

func normalizeScopeLimits(l ScopeLimits) ScopeLimits {
	if l.MaxDepth <= 0 {
		l.MaxDepth = defaultScopeLimits.MaxDepth
	}
	if l.MaxOutpoints <= 0 {
		l.MaxOutpoints = defaultScopeLimits.MaxOutpoints
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = defaultScopeLimits.MaxBytes
	}
	return l
}

func (l ScopeLimits) key() string {
	return strconv.Itoa(l.MaxDepth) + "|" + strconv.Itoa(l.MaxOutpoints) + "|" + strconv.FormatInt(l.MaxBytes, 10)
}

func scopeCacheKey(origin, latestOutpoint string, limits ScopeLimits) string {
	return origin + "|" + latestOutpoint + "|" + normalizeScopeLimits(limits).key()
}

func (c *scopeCache) forgetKey(origin, latest string, limits ScopeLimits) {
	key := scopeCacheKey(origin, latest, limits)
	c.mu.Lock()
	result := c.byKey[key]
	c.removeKeyLocked(origin, key)
	c.mu.Unlock()
	if result == nil {
		return
	}
	outpoints := make([]string, 0, len(result.set))
	for op := range result.set {
		outpoints = append(outpoints, op)
	}
	if neg, ok := c.content.(*negativeCachingFetcher); ok {
		neg.forgetOutpoints(outpoints)
	}
}

func (l ScopeLimits) value(name string) int64 {
	switch name {
	case "depth":
		return int64(l.MaxDepth)
	case "outpoints":
		return int64(l.MaxOutpoints)
	default:
		return l.MaxBytes
	}
}

// ScopeTruncation is one cached site scope that hit a deterministic bound.
type ScopeTruncation struct {
	Origin string `json:"origin"`
	Limit  string `json:"limit"`
	Value  int64  `json:"value"`
}

func firstTruncation(result *scopeResult) (string, int64, bool) {
	for _, name := range []string{"depth", "outpoints", "bytes"} {
		if result.truncatedBy[name] {
			return name, result.limits.value(name), true
		}
	}
	return "", 0, false
}

func logTruncation(logger *slog.Logger, counters *Counters, origin string, result *scopeResult) {
	name, value, ok := firstTruncation(result)
	if !ok {
		return
	}
	logger.Warn("gateway content scope truncated", "origin", origin, "limit", name, "value", value)
	if counters != nil {
		counters.ScopeTruncated.Add(1)
	}
}

func (c *scopeCache) truncations() []ScopeTruncation {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool)
	var result []ScopeTruncation
	for _, cached := range c.byKey {
		for _, name := range []string{"depth", "outpoints", "bytes"} {
			if !cached.truncatedBy[name] {
				continue
			}
			key := cached.origin + "\x00" + name
			if seen[key] {
				continue
			}
			seen[key] = true
			result = append(result, ScopeTruncation{Origin: cached.origin, Limit: name, Value: cached.limits.value(name)})
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Origin != result[j].Origin {
			return result[i].Origin < result[j].Origin
		}
		return result[i].Limit < result[j].Limit
	})
	return result
}

// ScopeTruncations lists deterministic bounds held in the site cache.
func (sh *SiteHandler) ScopeTruncations() []ScopeTruncation { return sh.scope.truncations() }

// ScopeTruncations lists deterministic bounds held in the content index cache.
func (x *ScopeIndex) ScopeTruncations() []ScopeTruncation {
	if x == nil {
		return nil
	}
	return x.scope.truncations()
}

// SetScopeObservability attaches the gateway's aggregate counter and logger.
func (x *ScopeIndex) SetScopeObservability(counters *Counters, logger *slog.Logger) {
	if x == nil {
		return
	}
	x.scope.mu.Lock()
	x.scope.counters = counters
	if logger != nil {
		x.scope.logger = logger
	}
	uncounted := 0
	if counters != nil {
		for key, result := range x.scope.byKey {
			if len(result.truncatedBy) == 0 {
				continue
			}
			if _, seen := x.scope.counted[key]; !seen {
				x.scope.counted[key] = struct{}{}
				uncounted++
			}
		}
	}
	x.scope.mu.Unlock()
	if counters != nil {
		counters.ScopeTruncated.Add(int64(uncounted))
	}
}

// SiteLimitsFile is the daemon-owned per-site scope-limit overlay.
func SiteLimitsFile(dataDir string) string { return filepath.Join(dataDir, siteLimitsFileName) }

func siteLimitKey(entry sitesfile.Entry) string { return entry.Kind + "\x00" + entry.Value }

// ReadSiteLimits reads the complete limits overlay. A missing file is empty.
func ReadSiteLimits(path string) (map[string]SiteScopeLimits, error) {
	result := make(map[string]SiteScopeLimits)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return nil, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for lineNo := 1; scanner.Scan(); lineNo++ {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) < 4 || len(fields)%2 != 0 {
			return nil, fmt.Errorf("invalid site limits line %d", lineNo)
		}
		entry, err := parseSiteLimitEntry(fields[0], fields[1])
		if err != nil {
			return nil, fmt.Errorf("invalid site limits line %d", lineNo)
		}
		var limits SiteScopeLimits
		for i := 2; i < len(fields); i += 2 {
			if err := setLimitField(&limits, fields[i], fields[i+1]); err != nil {
				return nil, fmt.Errorf("invalid site limits line %d", lineNo)
			}
		}
		if limits.Empty() || ValidateSiteScopeLimits(limits) != nil {
			return nil, fmt.Errorf("invalid site limits line %d", lineNo)
		}
		result[siteLimitKey(entry)] = limits
	}
	if scanner.Err() != nil {
		return nil, fmt.Errorf("invalid site limits file")
	}
	return result, nil
}

func parseSiteLimitEntry(kind, value string) (sitesfile.Entry, error) {
	switch kind {
	case "domain":
		if v, ok := sitesfile.ValidateDomain(value); ok {
			return sitesfile.Entry{Kind: kind, Value: v}, nil
		}
	case "origin":
		if v, ok := sitesfile.ValidateOrigin(value); ok {
			return sitesfile.Entry{Kind: kind, Value: v}, nil
		}
	}
	return sitesfile.Entry{}, fmt.Errorf("invalid site entry")
}

func setLimitField(limits *SiteScopeLimits, name, raw string) error {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid %s", name)
	}
	switch name {
	case "max_depth":
		v := int(n)
		limits.MaxDepth = &v
	case "max_outpoints":
		v := int(n)
		limits.MaxOutpoints = &v
	case "max_bytes":
		v := n
		limits.MaxBytes = &v
	default:
		return fmt.Errorf("unknown field %s", name)
	}
	return nil
}

// SetSiteLimits replaces one entry's sparse override atomically.
func SetSiteLimits(path string, entry sitesfile.Entry, limits SiteScopeLimits) error {
	normalized, err := parseSiteLimitEntry(entry.Kind, entry.Value)
	if err != nil {
		return err
	}
	entry = normalized
	if limits.Empty() {
		return fmt.Errorf("at least one scope limit is required")
	}
	if err := ValidateSiteScopeLimits(limits); err != nil {
		return err
	}
	return rewriteSiteLimits(path, func(all map[string]siteLimitRecord) {
		all[siteLimitKey(entry)] = siteLimitRecord{Entry: entry, Limits: limits}
	})
}

// RemoveSiteLimits removes one entry's override atomically.
func RemoveSiteLimits(path string, entry sitesfile.Entry) (bool, error) {
	normalized, err := parseSiteLimitEntry(entry.Kind, entry.Value)
	if err != nil {
		return false, err
	}
	entry = normalized
	removed := false
	err = rewriteSiteLimits(path, func(all map[string]siteLimitRecord) {
		key := siteLimitKey(entry)
		_, removed = all[key]
		delete(all, key)
	})
	return removed, err
}

type siteLimitRecord struct {
	Entry  sitesfile.Entry
	Limits SiteScopeLimits
}

func rewriteSiteLimits(path string, change func(map[string]siteLimitRecord)) error {
	return sitesfile.WithLock(path, func() error {
		parsed, err := ReadSiteLimits(path)
		if err != nil {
			return err
		}
		all := make(map[string]siteLimitRecord, len(parsed)+1)
		for key, limits := range parsed {
			kind, value, _ := strings.Cut(key, "\x00")
			all[key] = siteLimitRecord{Entry: sitesfile.Entry{Kind: kind, Value: value}, Limits: limits}
		}
		change(all)
		keys := make([]string, 0, len(all))
		for key := range all {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var out strings.Builder
		for _, key := range keys {
			r := all[key]
			fmt.Fprintf(&out, "%s %s", r.Entry.Kind, r.Entry.Value)
			if r.Limits.MaxDepth != nil {
				fmt.Fprintf(&out, " max_depth %d", *r.Limits.MaxDepth)
			}
			if r.Limits.MaxOutpoints != nil {
				fmt.Fprintf(&out, " max_outpoints %d", *r.Limits.MaxOutpoints)
			}
			if r.Limits.MaxBytes != nil {
				fmt.Fprintf(&out, " max_bytes %d", *r.Limits.MaxBytes)
			}
			out.WriteByte('\n')
		}
		return sitesfile.AtomicWriteSiteFile(path, []byte(out.String()))
	})
}

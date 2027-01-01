package gateway

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	contentpkg "github.com/BSVanon/Anvil/internal/content"
	"golang.org/x/sync/singleflight"
)

const (
	siteMapContentType = "ord-fs/json"
	siteMapMaxEntries  = 16_384
	SiteMapMaxBytes    = 4 * 1024 * 1024
	siteMapMaxBody     = SiteMapMaxBytes
	siteMapMaxPath     = 512
	siteMapCacheMaps   = 64
	siteMapCacheBytes  = 64 * 1024 * 1024

	// siteMapCacheResultOverhead covers the retained result's slice/map
	// headers and cache bookkeeping. siteMapCacheEntryOverhead conservatively
	// covers each ordered entry's string headers plus the byPath map's string
	// headers and buckets. String data is counted separately below.
	siteMapCacheResultOverhead int64 = 128
	siteMapCacheEntryOverhead  int64 = 128
	siteMapCacheVerdictSize    int64 = 128
)

// SiteMapStatus is the operator-facing summary of one effective site version.
type SiteMapStatus struct {
	Present bool
	Valid   bool
	Entries int
	Error   string
}

type siteMapEntry struct {
	path     string
	outpoint string
}

// SiteMapEntry is one path and its normalized outpoint.
type SiteMapEntry struct {
	Path     string
	Outpoint string
}

// SiteMapView exposes a map verdict, ordered entries, and exact path lookups.
type SiteMapView struct {
	Present bool
	Valid   bool
	Reason  string
	Entries []SiteMapEntry
	ByPath  map[string]string
}

// ParseSiteMap applies the same map parser used by the gateway.
func ParseSiteMap(contentType string, data []byte) SiteMapView {
	parsed := parseSiteMap(contentType, data)
	view := SiteMapView{Present: parsed.Present, Valid: parsed.Valid, Reason: parsed.Error, ByPath: parsed.byPath}
	if len(parsed.ordered) > 0 {
		view.Entries = make([]SiteMapEntry, 0, len(parsed.ordered))
		for _, entry := range parsed.ordered {
			view.Entries = append(view.Entries, SiteMapEntry{Path: entry.path, Outpoint: entry.outpoint})
		}
	}
	return view
}

type siteMapResult struct {
	SiteMapStatus
	ordered       []siteMapEntry
	byPath        map[string]string
	fetchError    string
	notFound      string
	waitCancelled bool
	data          []byte // only returned to the request that fetched a non-map
	contentType   string
	cacheSize     int64
}

func isSiteMapContentType(contentType string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(base)) == siteMapContentType
}

func parseSiteMap(contentType string, data []byte) siteMapResult {
	if !isSiteMapContentType(contentType) {
		return siteMapResult{cacheSize: siteMapCacheVerdictSize}
	}
	result := siteMapResult{SiteMapStatus: SiteMapStatus{Present: true}}
	invalid := func(reason string) siteMapResult {
		// Do not retain a partial parse. Besides avoiding a partial serving
		// result, this keeps invalid verdicts tiny and cacheable regardless of
		// the body size that produced them.
		return siteMapResult{
			SiteMapStatus: SiteMapStatus{Present: true, Error: reason},
			cacheSize:     siteMapCacheVerdictSize,
		}
	}
	if len(data) > siteMapMaxBody {
		return invalid("body too large")
	}
	if !utf8.Valid(data) {
		return invalid("invalid utf-8")
	}
	if len(data) >= 3 && string(data[:3]) == "\xef\xbb\xbf" {
		return invalid("bom")
	}

	decoder := json.NewDecoder(strings.NewReader(string(data)))
	first, err := decoder.Token()
	if err != nil {
		return invalid("invalid json")
	}
	if delim, ok := first.(json.Delim); !ok || delim != '{' {
		return invalid("non-object")
	}
	result.byPath = make(map[string]string)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return invalid("invalid json")
		}
		key, ok := token.(string)
		if !ok {
			return invalid("invalid json")
		}
		if _, duplicate := result.byPath[key]; duplicate {
			return invalid("duplicate key")
		}
		if len(result.ordered) >= siteMapMaxEntries {
			return invalid("entry limit")
		}
		if reason := validateSiteMapPath(key); reason != "" {
			return invalid(reason)
		}
		valueToken, err := decoder.Token()
		if err != nil {
			return invalid("invalid json")
		}
		value, ok := valueToken.(string)
		if !ok {
			return invalid("non-string value")
		}
		value = strings.TrimPrefix(value, "ord://")
		outpoint, ok := parseOutpoint(value)
		if !ok {
			return invalid("invalid outpoint")
		}
		result.byPath[key] = outpoint
		result.ordered = append(result.ordered, siteMapEntry{path: key, outpoint: outpoint})
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return invalid("invalid json")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return invalid("trailing data")
	}
	result.Valid = true
	result.Entries = len(result.ordered)
	result.cacheSize = siteMapRetainedSize(result.ordered)
	return result
}

func siteMapRetainedSize(entries []siteMapEntry) int64 {
	size := siteMapCacheResultOverhead
	for _, entry := range entries {
		size += int64(len(entry.path)+len(entry.outpoint)) + siteMapCacheEntryOverhead
	}
	return size
}

func validateSiteMapPath(path string) string {
	if path == "" || strings.HasPrefix(path, "/") {
		return "leading slash"
	}
	if len(path) > siteMapMaxPath {
		return "path too long"
	}
	if strings.HasPrefix(path, "content/") {
		return "reserved path"
	}
	for _, r := range path {
		if r == '\\' || r == '?' || r == '#' || unicode.IsControl(r) {
			return "invalid path character"
		}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" {
			return "empty segment"
		}
		if segment == "." || segment == ".." {
			return "dot segment"
		}
	}
	return ""
}

// SiteMapRootExpander admits every unique map target in stable map order.
func SiteMapRootExpander(contentType string, data []byte) []string {
	parsed := parseSiteMap(contentType, data)
	if !parsed.Valid {
		return nil
	}
	seen := make(map[string]struct{}, len(parsed.ordered))
	out := make([]string, 0, len(parsed.ordered))
	for _, entry := range parsed.ordered {
		if _, ok := seen[entry.outpoint]; ok {
			continue
		}
		seen[entry.outpoint] = struct{}{}
		out = append(out, entry.outpoint)
	}
	return out
}

type siteMapCacheEntry struct {
	key    string
	result siteMapResult
}

type siteMapLoadTestHooks struct {
	attached     func()
	fetchContext func(context.Context)
}

type siteMapCache struct {
	content   contentFetcher
	mu        sync.Mutex
	items     map[string]*list.Element
	lru       *list.List
	bytes     int64
	sf        singleflight.Group
	testHooks *siteMapLoadTestHooks
}

func newSiteMapCache(content contentFetcher) *siteMapCache {
	return &siteMapCache{content: content, items: make(map[string]*list.Element), lru: list.New()}
}

func (c *siteMapCache) get(outpoint string) (siteMapResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element := c.items[outpoint]
	if element == nil {
		return siteMapResult{}, false
	}
	c.lru.MoveToFront(element)
	return element.Value.(*siteMapCacheEntry).result, true
}

func (c *siteMapCache) put(outpoint string, result siteMapResult) {
	result.data, result.contentType = nil, ""
	if result.cacheSize <= 0 {
		result.cacheSize = 1
	}
	if result.cacheSize > siteMapCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.items[outpoint]; old != nil {
		c.bytes -= old.Value.(*siteMapCacheEntry).result.cacheSize
		c.lru.Remove(old)
		delete(c.items, outpoint)
	}
	for c.lru.Len() >= siteMapCacheMaps || c.bytes+result.cacheSize > siteMapCacheBytes {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(*siteMapCacheEntry)
		c.bytes -= entry.result.cacheSize
		delete(c.items, entry.key)
		c.lru.Remove(oldest)
	}
	element := c.lru.PushFront(&siteMapCacheEntry{key: outpoint, result: result})
	c.items[outpoint] = element
	c.bytes += result.cacheSize
}

func (c *siteMapCache) load(ctx context.Context, outpoint string) siteMapResult {
	return c.loadWith(ctx, outpoint, true, true, false, outpoint)
}

// loadAPI keeps API-host misses from displacing useful maps. The shared fetch
// is detached and bounded like site-host loading, while each caller may stop
// waiting independently.
func (c *siteMapCache) loadAPI(ctx context.Context, outpoint string) siteMapResult {
	return c.loadWith(ctx, outpoint, true, false, true, "api:"+outpoint)
}

func (c *siteMapCache) loadWith(ctx context.Context, outpoint string, detached, cacheNonMaps, classifyNotFound bool, flightKey string) siteMapResult {
	if cached, ok := c.get(outpoint); ok {
		return cached
	}
	result := c.sf.DoChan(flightKey, func() (any, error) {
		if cached, ok := c.get(outpoint); ok {
			return cached, nil
		}
		txid, vout, ok := splitOutpoint(outpoint)
		if !ok {
			return siteMapResult{fetchError: "invalid version outpoint"}, nil
		}
		fetchCtx := ctx
		cancel := func() {}
		if detached {
			fetchCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), scopeScanTimeout)
		}
		defer cancel()
		if c.testHooks != nil && c.testHooks.fetchContext != nil {
			c.testHooks.fetchContext(fetchCtx)
		}
		data, contentType, err := c.content.Inscription(fetchCtx, txid, vout)
		if err != nil {
			if classifyNotFound {
				if message, ok := contentpkg.NotFoundMessage(err); ok {
					return siteMapResult{notFound: message}, nil
				}
			}
			return siteMapResult{fetchError: "fetch failed"}, nil
		}
		result := parseSiteMap(contentType, data)
		if !result.Present {
			result.data, result.contentType = data, contentType
		}
		if result.cacheSize == 0 {
			result.cacheSize = 1
		}
		if result.Present || cacheNonMaps {
			c.put(outpoint, result)
		}
		return result, nil
	})
	if c.testHooks != nil && c.testHooks.attached != nil {
		c.testHooks.attached()
	}
	select {
	case shared := <-result:
		return shared.Val.(siteMapResult)
	case <-ctx.Done():
		return siteMapResult{waitCancelled: true}
	}
}

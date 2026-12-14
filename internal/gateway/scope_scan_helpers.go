package gateway

import (
	"strconv"
	"strings"
)

type frontierNode struct {
	outpoint string
	depth    int
}

func (r *scopeResult) has(outpoint string) bool {
	_, ok := r.set[outpoint]
	return ok
}

// splitOutpoint splits a normalised "txid_vout" string into its parts.
func splitOutpoint(outpoint string) (txid string, vout int, ok bool) {
	txid, voutStr, hasSep := strings.Cut(outpoint, "_")
	if !hasSep {
		return "", 0, false
	}
	n, err := strconv.Atoi(voutStr)
	if err != nil || n < 0 {
		return "", 0, false
	}
	return txid, n, true
}

// isScannableText reports whether contentType is one of the scannable text
// kinds: HTML, CSS, JS, SVG or JSON.
func isScannableText(contentType string) bool {
	ct := strings.ToLower(contentType)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	switch strings.TrimSpace(ct) {
	case "text/html", "text/css", "text/javascript", "application/javascript",
		"application/json", "text/json", "image/svg+xml":
		return true
	default:
		return false
	}
}

func admitScopeRoots(origin, latestOutpoint string, limits ScopeLimits, versionCount int) (map[string]struct{}, map[string]struct{}) {
	visited := make(map[string]struct{}, min(limits.MaxOutpoints, versionCount+2))
	rootSet := make(map[string]struct{}, versionCount+2)
	for _, root := range []string{origin, latestOutpoint} {
		visited[root] = struct{}{}
		rootSet[root] = struct{}{}
	}
	return visited, rootSet
}

func admitVersionRoots(visited, rootSet map[string]struct{}, limits ScopeLimits, versions []string, truncated map[string]bool) []string {
	admitted := make([]string, 0, len(versions))
	for _, root := range versions {
		if _, rootAlready := rootSet[root]; rootAlready {
			continue
		}
		if _, seen := visited[root]; !seen {
			if len(visited) >= limits.MaxOutpoints {
				truncated["outpoints"] = true
				continue
			}
			visited[root] = struct{}{}
		}
		rootSet[root] = struct{}{}
		admitted = append(admitted, root)
	}
	return admitted
}

func outpointLimitStops(queue []frontierNode, visited, limit int, origin, latest string, truncated map[string]bool) bool {
	if visited < limit {
		return false
	}
	truncated["outpoints"] = true
	next := queue[0].outpoint
	return next != origin && next != latest
}

func (c *scopeCache) removeKeyLocked(origin, key string) {
	delete(c.byKey, key)
	delete(c.warned, key)
	delete(c.counted, key)
	delete(c.keyOf[origin], key)
	if len(c.keyOf[origin]) == 0 {
		delete(c.keyOf, origin)
	}
}

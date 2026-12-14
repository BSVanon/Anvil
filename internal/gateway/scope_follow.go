package gateway

import (
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

// scopeRefRe keeps the base reference rule and additionally captures either
// supported version suffix. It remains a raw substring scan, not a parser.
var scopeRefRe = regexp.MustCompile(`/content/([0-9a-fA-F]{64})_([0-9]+)(?::(-1|[0-9]+)|\?seq=(-1|[0-9]+))?`)

type scopeFollow struct {
	locator string
	seq     int
	content string
}

// RootExpander lets a later slice discover additional roots from a root's
// bytes. Nil is the shipped no-op behavior.
type RootExpander func(contentType string, data []byte) []string

type scopeScanOptions struct {
	resolver     content.VersionResolver
	rootExpander RootExpander
}

func followSequence(match []string) (int, bool) {
	raw := ""
	if len(match) > 3 {
		raw = match[3]
	}
	if raw == "" && len(match) > 4 {
		raw = match[4]
	}
	if raw == "" {
		return 0, false
	}
	seq, err := strconv.Atoi(raw)
	return seq, err == nil
}

func resolveScopeFollow(resolver content.VersionResolver, locator string, seq int) (scopeFollow, bool, error) {
	if resolver == nil {
		return scopeFollow{}, false, nil
	}
	resolved, err := resolver.ResolveVersionAt(locator, seq)
	if errors.Is(err, content.ErrNotTracked) || errors.Is(err, content.ErrNoVersion) {
		return scopeFollow{}, false, nil
	}
	if err != nil {
		return scopeFollow{}, false, err
	}
	outpoint, ok := parseOutpoint(resolved.ContentOutpoint)
	if !ok {
		return scopeFollow{}, false, errors.New("invalid resolved content outpoint")
	}
	return scopeFollow{locator: locator, seq: seq, content: outpoint}, true, nil
}

func (c *scopeCache) followsCurrent(result *scopeResult, now time.Time) bool {
	if len(result.follows) == 0 || c.resolver == nil {
		return true
	}
	if !result.followsChecked.IsZero() && now.Sub(result.followsChecked) < scopeIncompleteCacheTTL {
		return true
	}
	result.followsChecked = now
	for _, previous := range result.follows {
		current, tracked, err := resolveScopeFollow(c.resolver, previous.locator, previous.seq)
		if err != nil || !tracked || current.content != previous.content {
			return false
		}
	}
	return true
}

func (c *scopeCache) followRefreshDue(result *scopeResult, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return result != nil && len(result.follows) > 0 &&
		(result.followsChecked.IsZero() || now.Sub(result.followsChecked) >= scopeIncompleteCacheTTL)
}

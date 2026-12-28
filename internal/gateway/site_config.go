package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	siteConfigMapKey       = "_anvil/site.json"
	siteConfigMaxBytes     = 65_536
	siteConfigMaxDepth     = 8
	siteConfigMaxTokens    = 4_096
	siteConfigMaxFallbacks = 64
	siteConfigMaxHeader    = 4_096
	siteConfigHSTS         = "Strict-Transport-Security"
)

var siteConfigHeaderNames = [...]string{
	"Content-Security-Policy",
	siteConfigHSTS,
	"Referrer-Policy",
	"Permissions-Policy",
}

// SiteHeader holds a canonical name and the publisher's exact header value.
type SiteHeader struct{ Name, Value string }

// SiteConfigIssue counts occurrences of a fixed diagnostic code.
type SiteConfigIssue struct {
	Code  string
	Count int
}

// Fallback maps a decoded path prefix to an exact key in the same site map.
type Fallback struct{ Prefix, File string }

// EffectiveSiteConfig is the result of evaluating the file against its site map.
type EffectiveSiteConfig struct {
	Listed         bool
	Applied        bool
	Fallbacks      []Fallback
	Headers        []SiteHeader
	DroppedHeaders []string
	Issues         []SiteConfigIssue
}

func (c *EffectiveSiteConfig) addIssue(code string) {
	for i := range c.Issues {
		if c.Issues[i].Code == code {
			c.Issues[i].Count++
			return
		}
	}
	c.Issues = append(c.Issues, SiteConfigIssue{Code: code, Count: 1})
}

// siteConfigParser walks all members, including fields the evaluator ignores.
type siteConfigParser struct {
	decoder   *json.Decoder
	tokens    int
	maxTokens int
	maxDepth  int
	issue     string
	duplicate bool
}

func parseSiteConfig(raw []byte) (map[string]any, string) {
	if len(raw) > siteConfigMaxBytes {
		return nil, "too_large"
	}
	return parseStrictJSONObject(raw, siteConfigMaxDepth, siteConfigMaxTokens)
}

func parseStrictJSONObject(raw []byte, maxDepth, maxTokens int) (map[string]any, string) {
	if !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || !validSiteConfigSurrogates(raw) {
		return nil, "invalid_json"
	}
	p := siteConfigParser{decoder: json.NewDecoder(bytes.NewReader(raw)), maxDepth: maxDepth, maxTokens: maxTokens}
	p.decoder.UseNumber()
	if p.nextToken() != json.Delim('{') {
		return nil, "invalid_json"
	}
	root := p.object(1)
	if p.issue == "" {
		if _, err := p.decoder.Token(); err != io.EOF {
			p.issue = "invalid_json"
		} else if p.duplicate {
			p.issue = "duplicate_key"
		}
	}
	return root, p.issue
}

// Check escape pairing before json.Decoder can replace an unpaired surrogate.
// The token walk still checks JSON syntax, including where escapes may appear.
func validSiteConfigSurrogates(raw []byte) bool {
	for {
		slash := bytes.IndexByte(raw, '\\')
		if slash < 0 {
			return true
		}
		raw = raw[slash+1:]
		if len(raw) == 0 {
			return false
		}
		if raw[0] != 'u' {
			raw = raw[1:]
			continue
		}
		if len(raw) < 5 {
			return false
		}
		unit, err := strconv.ParseUint(string(raw[1:5]), 16, 16)
		if err != nil {
			return false
		}
		raw = raw[5:]
		if unit < 0xd800 || unit > 0xdfff {
			continue
		}
		if unit >= 0xdc00 || len(raw) < 6 || !bytes.HasPrefix(raw, []byte("\\u")) {
			return false
		}
		low, err := strconv.ParseUint(string(raw[2:6]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		raw = raw[6:]
	}
}

func (p *siteConfigParser) nextToken() json.Token {
	p.tokens++
	if p.tokens <= p.maxTokens {
		if token, err := p.decoder.Token(); err == nil {
			return token
		}
	}
	p.issue = "invalid_json"
	return nil
}

func (p *siteConfigParser) value(depth int) any {
	token := p.nextToken()
	switch token {
	case json.Delim('{'), json.Delim('['):
		if depth > p.maxDepth {
			p.issue = "invalid_json"
			return nil
		}
		if token == json.Delim('{') {
			return p.object(depth)
		}
		return p.array(depth)
	default:
		return token
	}
}

func (p *siteConfigParser) object(depth int) map[string]any {
	fields := make(map[string]any)
	for p.issue == "" && p.decoder.More() {
		key, ok := p.nextToken().(string)
		if !ok {
			p.issue = "invalid_json"
			return nil
		}
		if _, exists := fields[key]; exists {
			p.duplicate = true
		}
		fields[key] = p.value(depth + 1)
	}
	if p.issue == "" && p.nextToken() != json.Delim('}') {
		p.issue = "invalid_json"
	}
	return fields
}

func (p *siteConfigParser) array(depth int) []any {
	var items []any
	for p.issue == "" && p.decoder.More() {
		items = append(items, p.value(depth+1))
	}
	if p.issue == "" && p.nextToken() != json.Delim(']') {
		p.issue = "invalid_json"
	}
	return items
}

func reservedSiteFallbackPath(path string) bool {
	head, _, _ := strings.Cut(path, "/")
	switch head {
	case "content", "_anvil", ".well-known":
		return true
	default:
		return false
	}
}

func validSiteFallbackPrefix(prefix string) bool {
	return len(prefix) <= siteMapMaxPath &&
		!reservedSiteFallbackPath(prefix) &&
		validateSiteMapPath(strings.TrimSuffix(prefix, "/")) == ""
}

func (c *EffectiveSiteConfig) evaluateHeaders(raw any) {
	fields, ok := raw.(map[string]any)
	if !ok {
		c.addIssue("header_invalid")
		return
	}

	var declarations [len(siteConfigHeaderNames)]int
	var values [len(siteConfigHeaderNames)]any
	for name, value := range fields {
		i := slices.Index(siteConfigHeaderNames[:], http.CanonicalHeaderKey(name))
		if i < 0 {
			c.addIssue("header_unknown")
			continue
		}
		declarations[i]++
		values[i] = value
	}
	for i, name := range siteConfigHeaderNames {
		if declarations[i] == 0 {
			continue
		}
		if declarations[i] > 1 {
			c.addIssue("header_duplicate")
		} else if value, ok := values[i].(string); ok && validSiteHeaderValue(name, value) {
			c.Headers = append(c.Headers, SiteHeader{Name: name, Value: value})
			continue
		} else {
			c.addIssue("header_invalid")
		}
		c.DroppedHeaders = append(c.DroppedHeaders, name)
	}
}

func validSiteHeaderValue(name, value string) bool {
	if len(value) == 0 || len(value) > siteConfigMaxHeader {
		return false
	}
	for i := range len(value) {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return name != siteConfigHSTS || ValidateHSTS(value)
}

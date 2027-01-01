package gateway

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// EvaluateSiteConfig determines the effective config for the listed map file.
func EvaluateSiteConfig(raw []byte, byPath map[string]string) EffectiveSiteConfig {
	if _, listed := byPath[SiteConfigMapKey]; !listed {
		return EffectiveSiteConfig{}
	}
	return ParseSiteConfig(raw).Evaluate(byPath)
}

// ParsedSiteConfig holds immutable file facts. Its evaluation depends on
// the map listing the file, which may vary across versions.
type ParsedSiteConfig struct {
	fields map[string]any
	issue  string
}

func ParseSiteConfig(raw []byte) ParsedSiteConfig {
	if len(raw) > siteConfigMaxBytes {
		return OversizeSiteConfig()
	}
	fields, issue := parseStrictJSONObject(raw, siteConfigMaxDepth, siteConfigMaxTokens)
	return ParsedSiteConfig{fields, issue}
}

// OversizeSiteConfig is the parser verdict for a config refused at its read cap.
func OversizeSiteConfig() ParsedSiteConfig { return ParsedSiteConfig{issue: "too_large"} }

func (p ParsedSiteConfig) Evaluate(byPath map[string]string) EffectiveSiteConfig {
	_, listed := byPath[siteConfigMapKey]
	config := EffectiveSiteConfig{Listed: listed}
	if !listed {
		return config
	}
	if p.issue != "" {
		config.addIssue(p.issue)
		return config
	}
	fields := p.fields
	if version, ok := fields["v"].(json.Number); !ok || version != "1" {
		config.addIssue("unknown_version")
		return config
	}
	config.Applied = true
	if fallback, present := fields["fallback"]; present {
		config.evaluateFallbacks(fallback, byPath)
	}
	if headers, present := fields["headers"]; present {
		config.evaluateHeaders(headers)
	}
	return config
}

func (c *EffectiveSiteConfig) evaluateFallbacks(raw any, byPath map[string]string) {
	entries, ok := raw.([]any)
	if !ok {
		c.addIssue("fallback_invalid")
		return
	}
	if len(entries) > siteConfigMaxFallbacks {
		c.addIssue("fallback_limit")
		return
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		prefix, prefixOK := fields["prefix"].(string)
		file, fileOK := fields["file"].(string)
		if !prefixOK || !fileOK || !validSiteFallbackPrefix(prefix) || strings.HasPrefix(file, "_anvil/") {
			c.addIssue("fallback_invalid")
			continue
		}
		if _, exists := byPath[file]; !exists {
			c.addIssue("fallback_file_missing")
			continue
		}
		if _, exists := seen[prefix]; exists {
			c.addIssue("fallback_duplicate")
			continue
		}
		seen[prefix] = struct{}{}
		c.Fallbacks = append(c.Fallbacks, Fallback{Prefix: prefix, File: file})
	}
	slices.SortStableFunc(c.Fallbacks, func(a, b Fallback) int {
		return cmp.Compare(len(b.Prefix), len(a.Prefix))
	})
}

// MatchFallback returns the map key for the longest matching decoded path prefix.
func (c EffectiveSiteConfig) MatchFallback(decodedPath string) (file string, ok bool) {
	path := strings.TrimPrefix(decodedPath, "/")
	if path == "" || reservedSiteFallbackPath(path) {
		return "", false
	}
	for _, fallback := range c.Fallbacks {
		if strings.HasPrefix(path, fallback.Prefix) {
			return fallback.File, true
		}
	}
	return "", false
}

// HeadersFor returns the headers applicable to the request's transport.
func (c EffectiveSiteConfig) HeadersFor(tls bool) []SiteHeader {
	if tls {
		return slices.Clone(c.Headers)
	}
	var headers []SiteHeader
	for _, header := range c.Headers {
		if header.Name != siteConfigHSTS {
			headers = append(headers, header)
		}
	}
	return headers
}

// ValidateHSTS checks the directive syntax and max-age bound for site configs.
func ValidateHSTS(value string) bool {
	seen := make(map[string]struct{})
	for {
		value = strings.TrimLeft(value, " \t;")
		if value == "" {
			break
		}
		end := strings.IndexAny(value, "=;")
		if end < 0 {
			end = len(value)
		}
		name := strings.TrimRight(value[:end], " \t")
		value = value[end:]
		if !httpguts.ValidHeaderFieldName(name) {
			return false
		}
		name = strings.ToLower(name)
		if _, duplicate := seen[name]; duplicate {
			return false
		}
		seen[name] = struct{}{}

		hasArg := strings.HasPrefix(value, "=")
		var arg string
		if hasArg {
			var ok bool
			arg, value, ok = readHSTSArgument(strings.TrimLeft(value[1:], " \t"))
			if !ok {
				return false
			}
		}
		switch name {
		case "max-age":
			if len(arg) == 0 || len(arg) > 10 || strings.ContainsFunc(arg, func(r rune) bool {
				return r < '0' || r > '9'
			}) {
				return false
			}
		case "includesubdomains", "preload":
			if hasArg {
				return false
			}
		}
	}
	_, hasMaxAge := seen["max-age"]
	return hasMaxAge
}

// RFC 6797 §6.1 uses the RFC 2616 §2.2 token and quoted-string grammar.
func readHSTSArgument(value string) (arg, rest string, ok bool) {
	if !strings.HasPrefix(value, "\"") {
		arg, rest, _ = strings.Cut(value, ";")
		arg = strings.TrimRight(arg, " \t")
		return arg, rest, httpguts.ValidHeaderFieldName(arg)
	}

	var unescaped strings.Builder
	for i := 1; i < len(value); i++ {
		switch c := value[i]; c {
		case '"':
			rest = strings.TrimLeft(value[i+1:], " \t")
			return unescaped.String(), rest, rest == "" || rest[0] == ';'
		case '\\':
			i++
			if i == len(value) || value[i] > 0x7f {
				return "", "", false
			}
		default:
			if c != '\t' && (c < 0x20 || c == 0x7f) {
				return "", "", false
			}
		}
		unescaped.WriteByte(value[i])
	}
	return "", "", false
}

package txrelay

import (
	"sort"
	"strings"
)

const maxRemoteText = 200

// sanitizeRemoteText is the sole path from an untrusted response body into
// errors, API-visible messages, or logs. It removes configured credentials,
// bounds output, and makes every byte safe printable ASCII.
func (c *ARCClient) sanitizeRemoteText(raw []byte) string {
	text := string(raw)
	if c.redactor != nil {
		text = c.redactor.Replace(text)
	}

	shaped := []byte(text)
	if len(shaped) > maxRemoteText {
		shaped = shaped[:maxRemoteText]
	}
	for i, b := range shaped {
		if b < 0x20 || b > 0x7e {
			shaped[i] = '?'
		}
	}
	return string(shaped)
}

func newRemoteTextRedactor(endpoints []BroadcasterEndpoint) *strings.Replacer {
	keys := make(map[string]struct{})
	for _, endpoint := range endpoints {
		if len(endpoint.APIKey) >= 4 {
			keys[endpoint.APIKey] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})
	pairs := make([]string, 0, len(ordered)*2)
	for _, key := range ordered {
		pairs = append(pairs, key, "[redacted]")
	}
	return strings.NewReplacer(pairs...)
}

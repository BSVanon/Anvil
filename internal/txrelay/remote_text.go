package txrelay

import "strings"

const maxRemoteText = 200

// sanitizeRemoteText is the sole path from an untrusted response body into
// errors, API-visible messages, or logs. It removes configured credentials,
// bounds output, and makes every byte safe printable ASCII.
func (c *ARCClient) sanitizeRemoteText(raw []byte) string {
	text := string(raw)
	for _, endpoint := range c.endpoints {
		if len(endpoint.APIKey) >= 4 {
			text = strings.ReplaceAll(text, endpoint.APIKey, "[redacted]")
		}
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

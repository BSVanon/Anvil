package feeds

import (
	"net"
	"net/url"
	"strings"
)

// MaxAPIURLLen is the longest api_url a heartbeat may carry.
const MaxAPIURLLen = 512

// NormalizeAPIURL checks a node API base url for the heartbeat api_url field.
// It must be https with a host, no userinfo, query or fragment, and at most
// MaxAPIURLLen bytes. A path is allowed; one trailing "/" is stripped. The
// scheme and host are returned in lower case. Both the publisher and the
// reader of the heartbeat use this one rule.
func NormalizeAPIURL(raw string) (string, bool) {
	if raw == "" || len(raw) > MaxAPIURLLen {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return "", false
	}
	return strings.TrimSuffix("https://"+strings.ToLower(u.Host)+u.EscapedPath(), "/"), true
}

// PublicAPIURL is NormalizeAPIURL plus a public-host rule for a url read from
// a peer's heartbeat: an IP literal, a numeric last label (127.1, 0x7f.1), a
// single-label name (such as localhost), or a name under an internal suffix
// (internalHostSuffixes) is refused, so the node list never serves an internal
// address a peer chose.
func PublicAPIURL(raw string) (string, bool) {
	normalized, ok := NormalizeAPIURL(raw)
	if !ok {
		return "", false
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return "", false
	}
	host := strings.TrimRight(u.Hostname(), ".")
	if net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return "", false
	}
	last := host[strings.LastIndex(host, ".")+1:]
	if strings.HasPrefix(last, "0x") || strings.Trim(last, "0123456789") == "" {
		return "", false
	}
	for _, suffix := range internalHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return "", false
		}
	}
	return normalized, true
}

// internalHostSuffixes are name suffixes reserved for local or private use.
var internalHostSuffixes = []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"}

package push

import (
	"net/url"
	"strings"
)

// SubjectClaim is the VAPID "sub" claim (RFC 8292 section 2): a mailto: or
// https: URI. A contact that is a bare email gets the mailto: scheme; one that
// is already a mailto: or https: URI is used as it is. Otherwise the node's
// public URL is used when it is https, and else the claim is empty (omitted).
func SubjectClaim(contact, publicURL string) string {
	if c := strings.TrimSpace(contact); c != "" {
		lower := strings.ToLower(c)
		switch {
		case strings.HasPrefix(lower, "mailto:"):
			if validEmail(c[len("mailto:"):]) {
				return c
			}
		case strings.HasPrefix(lower, "https:"):
			if httpsURL(c) {
				return c
			}
		case validEmail(c):
			return "mailto:" + c
		}
	}
	if p := strings.TrimSpace(publicURL); httpsURL(p) {
		return p
	}
	return ""
}

// validEmail is a loose check of a bare address: one "@", text on both sides,
// and none of the characters that make a contact a free-form name or a
// "Name <addr>" form.
func validEmail(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	return ok && local != "" && domain != "" && !strings.ContainsAny(s, " \t\r\n<>:,;\\\"") && !strings.Contains(domain, "@")
}

func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != "" && !strings.ContainsAny(s, " \t\r\n")
}

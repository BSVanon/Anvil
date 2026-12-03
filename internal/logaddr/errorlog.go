package logaddr

import (
	"log"
	"regexp"
	"strings"
)

// net/http writes client addresses into its own error log ("http: TLS
// handshake error from 203.0.113.9:51234: ...", "http: panic serving ADDR:
// ...", "http2: server: error reading preface from client ADDR: ..."), and so
// does anything behind it, such as autocert handshake failures. Every
// http.Server in the daemon sets ErrorLog to ErrorLog(), whose writer
// rewrites those segments through Format; a guard test fails on a
// non-test http.Server literal that does not.
var httpAddrSegment = regexp.MustCompile(` (from client|from|serving) (\[[^\]]+\]:\d+|[^\s:]+:\d+)`)

// addrCandidate finds bracketed IPv6 (any port or zone) and runs of address
// characters; each is kept as an address only if it parses as one.
var addrCandidate = regexp.MustCompile(`\[[^\]\s]+\](?::\d+)?|[0-9A-Fa-f:.]+(?:%[A-Za-z0-9_.-]+)?`)

// scrubAddresses replaces every IPv4 and IPv6 literal in text (with or
// without port, bracketed, zoned or v4-mapped, on any line): under Off by
// "<addr>", under Prefix by its Format. Error texts embed both socket
// addresses ("read tcp 10.0.0.1:443->203.0.113.9:51234: ..."), so this runs
// over the whole text, not only the "from ADDR" segments.
func scrubAddresses(m Mode, text string) string {
	if m == Full {
		return text
	}
	return addrCandidate.ReplaceAllStringFunc(text, func(tok string) string {
		core, tail := tok, ""
		if !strings.HasPrefix(core, "[") {
			trimmed := strings.TrimRight(core, ":.")
			core, tail = trimmed, core[len(trimmed):]
		}
		if core == "" || !isAddressLiteral(core) {
			return tok
		}
		if v := Format(m, core); v != "" {
			return v + tail
		}
		return "<addr>" + tail
	})
}

// isAddressLiteral reports whether s is an IP, bare or host:port.
func isAddressLiteral(s string) bool {
	if _, ok := parseIP(s); ok {
		return true
	}
	return false
}

type errorLogWriter struct{}

func (errorLogWriter) Write(p []byte) (int, error) {
	m := Current()
	out := string(p)
	if m == Off { // drop the whole "from ADDR" / "serving ADDR" segment
		out = httpAddrSegment.ReplaceAllStringFunc(out, func(seg string) string {
			if sub := httpAddrSegment.FindStringSubmatch(seg); sub[1] == "serving" {
				return " serving"
			}
			return ""
		})
	}
	out = scrubAddresses(m, out)
	for len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	log.Print(out) // the process logger, as http's default ErrorLog would use
	return len(p), nil
}

// ErrorLog is the http.Server.ErrorLog every server uses. The setting is read
// on each write, so it follows log.client_addresses.
func ErrorLog() *log.Logger { return log.New(errorLogWriter{}, "", 0) }

// The HTTP servers use this writer to map net/http diagnostics to fixed
// forms, with optional client addresses and panic stack frames.
package logaddr

import (
	"log"
	"regexp"
	"strings"
)

// HTTPPanicHeading identifies the sanitized report passed to the process logger.
const HTTPPanicHeading = "http: panic serving: value withheld"

const httpPanicStackLimit = 64 << 10 // net/http and its bundled HTTP/2 server

var (
	httpAddrSegment = regexp.MustCompile(` (?:from client|from|serving) (\[[0-9A-Fa-f:.]+(?:%[A-Za-z0-9_.-]+)?\]:[0-9]+|[0-9.]+:[0-9]+)(?: |$)`)
	panicStackStart = regexp.MustCompile(`\ngoroutine [0-9]+ \[running\]:\n`)
	addrCandidate   = regexp.MustCompile(`\[[^\]\s]+\](?::\d+)?|[0-9A-Fa-f:.]+(?:%[A-Za-z0-9_.-]+)?`)
)

type errorLogWriter struct{}

func httpErrorAddress(m Mode, heading string) string {
	if m == Off {
		return ""
	}
	// Look for an address in the diagnostic heading, before the free-form
	// detail or a quoted argument. The namespace can itself contain a colon.
	heading = strings.TrimPrefix(strings.TrimPrefix(heading, "http2: server: "), "http2: ")
	heading = strings.TrimPrefix(heading, "http: ")
	heading, _, _ = strings.Cut(heading, ": ")
	heading, _, _ = strings.Cut(heading, "\"")
	match := httpAddrSegment.FindStringSubmatch(heading)
	if len(match) != 0 {
		if _, ok := parseIP(match[1]); ok {
			return " from " + Format(m, match[1])
		}
	}
	return ""
}

func scrubStackAddresses(m Mode, stack string) string {
	if m == Full {
		return stack
	}
	return addrCandidate.ReplaceAllStringFunc(stack, func(token string) string {
		core, tail := token, ""
		if !strings.HasPrefix(core, "[") {
			core = strings.TrimRight(core, ":.")
			tail = token[len(core):]
		}
		if _, ok := parseIP(core); !ok {
			return token
		}
		if addr := Format(m, core); addr != "" {
			return addr + tail
		}
		return "<addr>" + tail
	})
}

func (errorLogWriter) Write(p []byte) (int, error) {
	text := string(p)
	heading, _, _ := strings.Cut(text, "\n")
	var out string
	switch {
	case strings.HasPrefix(heading, "http: panic serving "), strings.HasPrefix(heading, "http2: panic serving "):
		out = HTTPPanicHeading
		// net/http appends the real stack after formatting the panic value.
		// The last header keeps a multiline value from faking a stack.
		stacks := panicStackStart.FindAllStringIndex(text, -1)
		if len(stacks) != 0 {
			stack := text[stacks[len(stacks)-1][0]+1:]
			if len(stack) == httpPanicStackLimit+1 {
				// log.Logger adds a newline when runtime.Stack fills the
				// buffer mid-line. A newline within the cap belongs to Go.
				stack = strings.TrimSuffix(stack, "\n")
			}
			out += "\n" + strings.TrimRight(PanicStack(stack), "\n")
		}
	case strings.HasPrefix(heading, "http: TLS handshake error from "):
		out = "http: TLS handshake error" + httpErrorAddress(Current(), heading) + ": error_class=handshake"
	default:
		out = "http: server error log withheld" + httpErrorAddress(Current(), heading)
	}
	log.Print(out)
	return len(p), nil
}

// ErrorLog is the http.Server.ErrorLog every server uses. The setting is read
// on each write, so it follows log.client_addresses.
func ErrorLog() *log.Logger { return log.New(errorLogWriter{}, "", 0) }

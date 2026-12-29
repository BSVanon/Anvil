package logaddr

import (
	"regexp"
	"strings"
)

var stackLocation = regexp.MustCompile(`^[^\s:]+:[0-9]+(?: \+0x[0-9a-f]+)?$`)

// PanicStack prepares a goroutine stack for a log line. Each frame keeps its
// function name and file:line; the raw argument words Go prints after a
// function name are withheld, because they can hold request values (a decoded
// height, a length, a pointer into a request); network addresses left in the
// text follow the operator's log.client_addresses mode.
func PanicStack(stack string) string {
	return scrubStackAddresses(Current(), WithholdStackArguments(stack))
}

// WithholdStackArguments replaces the argument list at the end of each
// function line of a Go traceback with "(...)" and strips directories from
// complete tab-indented file locations. An unterminated location may have
// been cut inside a directory name, even if its suffix looks like file:line.
func WithholdStackArguments(stack string) string {
	lines := strings.Split(stack, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "\t") {
			location := strings.TrimPrefix(line[strings.LastIndexAny(line, "/\\")+1:], "\t")
			if i < len(lines)-1 && stackLocation.MatchString(location) {
				lines[i] = "\t" + location
			} else {
				lines[i] = ""
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "goroutine ") || strings.HasPrefix(line, "created by ") {
			continue
		}
		if open := argumentListStart(line); open >= 0 {
			lines[i] = line[:open] + "(...)"
		}
	}
	return strings.Join(lines, "\n")
}

// argumentListStart returns the index of the "(" that opens the trailing
// argument list of a traceback function line, or -1 when there is nothing to
// withhold. Receiver groups such as "(*conn)" come earlier in the line and are
// kept; traceback arguments never contain parentheses, even when cut short.
func argumentListStart(line string) int {
	open := strings.LastIndexByte(line, '(')
	if open <= 0 || line[open-1] == '.' || line[open:] == "()" {
		return -1
	}
	return open
}

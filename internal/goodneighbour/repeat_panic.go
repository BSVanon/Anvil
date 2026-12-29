package goodneighbour

import (
	"crypto/sha256"
	"log/slog"
	"strings"
)

func repeatDigest(r slog.Record, normalized string) ([sha256.Size]byte, bool) {
	var stack string
	r.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "stack" && attr.Value.Kind() == slog.KindString && strings.HasPrefix(attr.Value.String(), "goroutine ") {
			stack = attr.Value.String()
			return false
		}
		return true
	})
	if stack == "" {
		return sha256.Sum256([]byte(normalized)), false
	}
	// Panic identity follows the frame locations. Goroutine IDs and argument
	// values can change between invocations of the same code.
	var identity strings.Builder
	identity.WriteString(normalized)
	_, frames, _ := strings.Cut(stack, "\n")
	for line := range strings.SplitSeq(frames, "\n") {
		switch {
		case strings.HasPrefix(line, "created by "):
			line, _, _ = strings.Cut(line, " in goroutine ")
		case !strings.HasPrefix(line, "\t"):
			if args := strings.LastIndexByte(line, '('); args >= 0 {
				line = line[:args]
			}
		}
		identity.WriteByte('\n')
		identity.WriteString(line)
	}
	return sha256.Sum256([]byte(identity.String())), true
}

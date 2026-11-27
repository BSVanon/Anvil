package releasechain

import (
	"fmt"
	"strconv"
)

const maxDisplayedHostileBytes = 128

// BoundedQuote quotes untrusted text without allowing it to dominate an error.
func BoundedQuote(value string) string {
	original := len(value)
	displayed := value
	if len(displayed) > maxDisplayedHostileBytes {
		displayed = displayed[:maxDisplayedHostileBytes]
	}
	quoted := strconv.QuoteToASCII(displayed)
	if original > len(displayed) {
		return fmt.Sprintf("%s (truncated; %d bytes total)", quoted, original)
	}
	return quoted
}

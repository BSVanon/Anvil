package relay

import (
	"mime"
	"net/http"
	"strings"
)

// maxAnswerHeaderBytes is the most the passed-through answer headers (names
// and values) may total before the answer is refused as too large.
const maxAnswerHeaderBytes = 8 << 10

// passThrough reports whether a request header may cross to the destination:
// X-Anvil-Capability, X-Bsv-Payment, Authorization when its scheme is
// PrivateToken, and every x-bsv-channel-* header. Nothing else crosses, so no
// BRC-31 header leaves.
func passThrough(name, value string) bool {
	lower := strings.ToLower(name)
	switch {
	case lower == "x-anvil-capability", lower == "x-bsv-payment", strings.HasPrefix(lower, "x-bsv-channel-"):
		return true
	case lower == "authorization":
		return privateTokenScheme(value)
	}
	return false
}

// admitted is the one rule for a request header: a name and a value net/http
// would send, in the pass-through set.
func admitted(name, value string) bool {
	return validHeaderName(name) && validHeaderValue(value) && passThrough(name, value)
}

// ValidateHeaders turns the caller's named headers into a request header. A
// name outside the pass-through set, an Authorization of another scheme, or a
// name or value net/http would not send refuses the whole request with
// ErrHeaderRefused; two names that differ only in case refuse it with
// ErrBadRequest.
func ValidateHeaders(in map[string]string) (http.Header, error) {
	for name, value := range in {
		if !admitted(name, value) {
			return nil, ErrHeaderRefused
		}
	}
	out := http.Header{}
	seen := make(map[string]bool, len(in))
	for name, value := range in {
		lower := strings.ToLower(name)
		if seen[lower] {
			return nil, ErrBadRequest
		}
		seen[lower] = true
		out.Add(name, value)
	}
	return out, nil
}

// copyHeaders copies src to dst, byte for byte and unread. A header the
// pass-through rule does not admit refuses the whole request.
func copyHeaders(dst, src http.Header) error {
	for name, values := range src {
		for _, v := range values {
			if !admitted(name, v) {
				return ErrHeaderRefused
			}
			dst.Add(name, v)
		}
	}
	return nil
}

// ValidateContentType accepts an empty value (no Content-Type is sent) or a
// media type mime.ParseMediaType parses, with no control character.
func ValidateContentType(value string) error {
	if value == "" {
		return nil
	}
	for _, c := range value {
		if c < 0x20 || c == 0x7f {
			return ErrBadRequest
		}
	}
	if _, _, err := mime.ParseMediaType(value); err != nil {
		return ErrBadRequest
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if !(c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

func validHeaderValue(value string) bool {
	for _, c := range value {
		if c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

func privateTokenScheme(value string) bool {
	scheme, _, _ := strings.Cut(value, " ")
	return strings.EqualFold(scheme, "PrivateToken")
}

// answerHeaders keeps only the destination's Content-Type and its payment
// answer headers (x-bsv-payment-* and x-bsv-channel-*). Together the kept
// headers may not exceed maxAnswerHeaderBytes, else ErrResponseTooLarge.
func answerHeaders(src http.Header) (http.Header, error) {
	dst := http.Header{}
	total := 0
	for name, values := range src {
		lower := strings.ToLower(name)
		if lower != "content-type" && !strings.HasPrefix(lower, "x-bsv-payment-") && !strings.HasPrefix(lower, "x-bsv-channel-") {
			continue
		}
		for _, v := range values {
			if total += len(name) + len(v); total > maxAnswerHeaderBytes {
				return nil, ErrResponseTooLarge
			}
		}
		dst[name] = append([]string(nil), values...)
	}
	return dst, nil
}

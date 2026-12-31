package handles

import (
	"errors"
	"net/netip"
	"strings"
)

type Handle string
type Domain string

var (
	ErrInvalidHandle = errors.New("invalid handle")
	ErrInvalidDomain = errors.New("invalid domain")
)

// ParseHandle normalizes a bare handle under BRC-169 §2.1. The caller
// separates any recipient tag before parsing the handle (BRC-169 §5.2).
func ParseHandle(s string) (Handle, error) {
	if len(s) == 0 || len(s) > 64 || !isASCII(s) {
		return "", ErrInvalidHandle
	}
	s = strings.ToLower(s)
	if !isAlnum(s[0]) || !isAlnum(s[len(s)-1]) {
		return "", ErrInvalidHandle
	}
	for i := range len(s) {
		c := s[i]
		if !isAlnum(c) && c != '.' && c != '_' && c != '-' {
			return "", ErrInvalidHandle
		}
	}
	return Handle(s), nil
}

// ParseDomain normalizes a dotted domain under BRC-169 §2.1 and RFC 1123
// §2.1. It rejects numeric final labels per the WHATWG URL Standard §3.5
// IPv4 parser's "ends in a number" checker.
func ParseDomain(s string) (Domain, error) {
	if len(s) > 253 || !isASCII(s) || !strings.Contains(s, ".") || strings.ContainsAny(s, "[]:") {
		return "", ErrInvalidDomain
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return "", ErrInvalidDomain
	}
	s = strings.ToLower(s)
	var lastAllDigits bool
	var lastLabel string
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrInvalidDomain
		}
		lastAllDigits = true
		lastLabel = label
		for i := range len(label) {
			c := label[i]
			if !isAlnum(c) && c != '-' {
				return "", ErrInvalidDomain
			}
			lastAllDigits = lastAllDigits && isDigit(c)
		}
	}
	if lastAllDigits || isHexIPv4Label(lastLabel) {
		return "", ErrInvalidDomain
	}
	return Domain(s), nil
}

func isHexIPv4Label(label string) bool {
	digits, ok := strings.CutPrefix(label, "0x")
	if !ok {
		return false
	}
	for i := range len(digits) {
		c := digits[i]
		if !isDigit(c) && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || isDigit(c)
}

func isDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

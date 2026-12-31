package testlog

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var escapedASCII = regexp.MustCompile(`\\+u00[0-7][0-9a-fA-F]`)

func unescapeASCII(value string) string {
	if !strings.Contains(value, `\u00`) {
		return value
	}
	return escapedASCII.ReplaceAllStringFunc(value, func(escape string) string {
		n, _ := strconv.ParseUint(escape[len(escape)-2:], 16, 8)
		return string(byte(n))
	})
}

var base64Encodings = []*base64.Encoding{
	base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding,
}

func rawForms(value []byte) []string {
	lower := hex.EncodeToString(value)
	forms := []string{lower, strings.ToUpper(lower)}
	for _, encoding := range base64Encodings {
		forms = append(forms, encoding.EncodeToString(value))
	}
	return forms
}

// RegisterExact adds a fixture value whose format prevents using a sentinel.
func (s *Sentinels) RegisterExact(kind, token string) {
	if s.exact == nil {
		s.exact = make(map[string]string)
	}
	if token != "" {
		s.exact[token] = kind
	}
}

func (s Sentinels) ContainsSentinel(value string) bool {
	s.exact = nil
	return len(s.findText("", value)) != 0
}

func (s Sentinels) HasExact(value string) bool {
	_, ok := s.exact[value]
	return ok
}

// RegisterByteArray tracks the JSON wire value and Go's plain slice rendering.
func (s *Sentinels) RegisterByteArray(kind string, value []byte) {
	rendered := fmt.Sprint(value)
	wire := strings.ReplaceAll(rendered, " ", ",")
	if s.byteArrays == nil {
		s.byteArrays = make(map[string]struct{})
	}
	s.byteArrays[wire] = struct{}{}
	s.RegisterExact(kind, wire)
	s.RegisterExact(kind, rendered)
}

func (s Sentinels) HasByteArray(wire string) bool {
	_, ok := s.byteArrays[wire]
	return ok
}

func exactTokenCount(value, token string) int {
	isWord := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '-'
	}
	count := 0
	for offset := 0; offset < len(value); {
		index := strings.Index(value[offset:], token)
		if index < 0 {
			break
		}
		start := offset + index
		offset = start + len(token)
		if (start == 0 || !isWord(token[0]) || !isWord(value[start-1])) &&
			(offset == len(value) || !isWord(token[len(token)-1]) || !isWord(value[offset])) {
			count++
		}
	}
	return count
}

func (s Sentinels) findText(surface, value string) []Finding {
	value = unescapeASCII(value)
	var found []Finding
	for _, token := range slices.Sorted(maps.Keys(s.exact)) {
		for range exactTokenCount(value, token) {
			found = append(found, Finding{surface, s.exact[token]})
		}
	}
	consume := func(kind, form string) {
		for n := strings.Count(value, form); n > 0; n-- {
			found = append(found, Finding{surface, kind})
		}
		value = strings.ReplaceAll(value, form, "\x00")
	}
	if s.TxID != "" {
		forms := []string{s.TxID, strings.ToLower(s.TxID), strings.ToUpper(s.TxID)}
		if raw, err := hex.DecodeString(s.TxID); err == nil {
			forms = append(forms, rawForms(raw)...)
			slices.Reverse(raw)
			for _, encoding := range base64Encodings {
				forms = append(forms, encoding.EncodeToString(raw))
			}
		}
		// A padded form includes its unpadded form. Consume complete outpoints
		// first and then the longest remaining representations of bare txids.
		slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
		for _, form := range forms {
			for _, sep := range []struct{ value, kind string }{
				{".", "dot outpoint"}, {":", "colon outpoint"}, {"_", "underscore outpoint"},
			} {
				var count int
				value, count = consumeOutpoints(value, form+sep.value)
				for range count {
					found = append(found, Finding{surface, sep.kind})
				}
			}
		}
		for _, form := range forms {
			consume("txid", form)
		}
	}
	kinds := s.textKinds()
	for _, kind := range slices.Sorted(maps.Keys(kinds)) {
		raw := kinds[kind]
		if raw == "" {
			continue
		}
		forms := append(rawForms([]byte(raw)), raw)
		slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
		for _, form := range forms {
			consume(kind, form)
		}
	}
	return found
}

// A vout is a complete decimal index. Reject leading zeroes so a prefix
// of a noncanonical index cannot take credit for a zero-vout occurrence.
func consumeOutpoints(value, prefix string) (string, int) {
	start := strings.Index(value, prefix)
	if start < 0 {
		return value, 0
	}
	var result strings.Builder
	var count, copied int
	for start >= 0 {
		first := start + len(prefix)
		end := first
		for end < len(value) && value[end] >= '0' && value[end] <= '9' {
			end++
		}
		if end > first && (end == first+1 || value[first] != '0') {
			result.WriteString(value[copied:start])
			result.WriteByte(0)
			copied = end
			count++
		}
		next := strings.Index(value[end:], prefix)
		if next < 0 {
			break
		}
		start = end + next
	}
	if count == 0 {
		return value, 0
	}
	result.WriteString(value[copied:])
	return result.String(), count
}

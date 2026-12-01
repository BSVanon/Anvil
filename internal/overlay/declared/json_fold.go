package declared

import (
	"bytes"
	"encoding/json"
	"unicode"
	"unicode/utf8"
)

// MemberMatch selects how decoded JSON object member names match declared names.
type MemberMatch string

const (
	MemberMatchExact     MemberMatch = "exact"
	MemberMatchCaseFold  MemberMatch = "case_fold"
	memberMatchNull      MemberMatch = "\x00null"
	memberMatchNonString MemberMatch = "\x00non_string"
	memberMatchEmpty     MemberMatch = "\x00empty"
)

// UnmarshalJSON preserves the distinction between an absent member_match and
// every explicit JSON value. The zero value is therefore reserved for absence.
func (m *MemberMatch) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*m = memberMatchNull
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		*m = memberMatchNonString
		return nil
	}
	if value == "" {
		*m = memberMatchEmpty
		return nil
	}
	*m = MemberMatch(value)
	return nil
}

// Matches reports whether member supplies name under this matching mode.
func (m MemberMatch) Matches(member, name string) bool {
	if member == name {
		return m == MemberMatchExact || m == MemberMatchCaseFold
	}
	return m == MemberMatchCaseFold && jsonFold(member) == jsonFold(name)
}

// jsonFold returns the key encoding/json uses for its case-insensitive
// struct-field match: ASCII a-z become A-Z, and every other rune becomes the
// smallest rune of its unicode.SimpleFold orbit. Invalid UTF-8 decodes as
// U+FFFD one byte at a time. Two names match case-insensitively exactly when
// their folded keys are equal, so the Kelvin sign folds like K and the long s
// folds like S.
func jsonFold(name string) string {
	out := make([]byte, 0, len(name))
	for i := 0; i < len(name); {
		if c := name[i]; c < utf8.RuneSelf {
			if 'a' <= c && c <= 'z' {
				c -= 'a' - 'A'
			}
			out = append(out, c)
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(name[i:])
		out = utf8.AppendRune(out, jsonFoldRune(r))
		i += n
	}
	return string(out)
}

func jsonFoldRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

// queryMembers tracks declared query member names, which must be distinct
// under jsonFold so that each body member matches at most one of them.
type queryMembers map[string]string

func (members queryMembers) add(name, typ string) error {
	if name == "" || len(name) > maxJSONKeyBytes {
		return fail(CodeInvalid, "query field names must be 1..%d bytes", maxJSONKeyBytes)
	}
	switch typ {
	case "string", "integer", "json", "array":
	default:
		return fail(CodeInvalid, "query field %q has invalid type %q", name, typ)
	}
	folded := jsonFold(name)
	if previous, duplicate := members[folded]; duplicate {
		if previous == name {
			return fail(CodeInvalid, "query field %q is duplicated", name)
		}
		return fail(CodeInvalid, "query field %q duplicates %q under case folding", name, previous)
	}
	members[folded] = name
	return nil
}

// has reports whether name is declared exactly.
func (members queryMembers) has(name string) bool {
	previous, exists := members[jsonFold(name)]
	return exists && previous == name
}

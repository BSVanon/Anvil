package lookups

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const identityAttributeFullCheckLimit = 8

var (
	errIdentityAttributeSideMissing = errors.New("identity attribute side value missing")
	errIdentityAttributeSource      = errors.New("identity attribute source certificate unreadable")
)

type identityAttributes struct {
	userName string
	fields   map[string]*regexp.Regexp
	anyShort *regexp.Regexp
	anyWords map[string]struct{}
}

// IdentityStorageManager.ts:61-77,101-131 defines normalization, fuzzy
// matching, and when any and userName take precedence.
func newIdentityAttributes(values map[string]string) identityAttributes {
	var attrs identityAttributes
	if any, ok := values["any"]; ok {
		value := normalizeIdentityAttribute(any)
		units := 0
		for _, r := range value {
			units += utf16.RuneLen(r)
		}
		switch {
		case units == 2:
			attrs.anyShort = identityFuzzyAttribute(value)
		case units > 2:
			attrs.anyWords = make(map[string]struct{})
			for _, word := range identityAttributeWords(value) {
				attrs.anyWords[foldIdentityWord(word)] = struct{}{}
			}
		}
		return attrs
	}
	attrs.fields = make(map[string]*regexp.Regexp)
	for name, raw := range values {
		value := normalizeIdentityAttribute(raw)
		if value == "" {
			continue
		}
		if name == "userName" {
			attrs.userName = value
		} else {
			attrs.fields[name] = identityFuzzyAttribute(value)
		}
	}
	return attrs
}

func (a identityAttributes) empty() bool {
	return a.userName == "" && len(a.fields) == 0 && a.anyShort == nil && a.anyWords == nil
}

func normalizeIdentityAttribute(value string) string {
	return strings.Join(strings.FieldsFunc(value, identityQuerySpace), " ")
}

// ECMAScript WhiteSpace and LineTerminator (IdentityStorageManager.ts:61-63).
func identityQuerySpace(r rune) bool {
	return r >= 0x2000 && r <= 0x200a ||
		strings.ContainsRune("\t\n\v\f\r \u00a0\u1680\u2028\u2029\u202f\u205f\u3000\ufeff", r)
}

func identityFuzzyAttribute(value string) *regexp.Regexp {
	tokens := strings.Split(value, " ")
	for i, token := range tokens {
		tokens[i] = regexp.QuoteMeta(token)
	}
	return regexp.MustCompile("(?i)" + strings.Join(tokens, ".*"))
}

func identityAttributeWords(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// D-3.2-1 and D-3.2-2 use whole words and the same Unicode simple folding
// as RE2's (?i), in place of IdentityStorageManager.ts:110-115's Mongo text search.
func foldIdentityWord(word string) string {
	return strings.Map(func(r rune) rune {
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			folded = min(folded, next)
		}
		return folded
	}, word)
}

func (a identityAttributes) match(ctx context.Context, view identitySnapshot, op *transaction.Outpoint, rec *identityRecordV2, fullChecks *int) (bool, error) {
	if rec.FieldsOmittedTruncated && *fullChecks >= identityAttributeFullCheckLimit {
		return false, errIdentityQueryTooBroad
	}
	fields := rec.Fields
	if len(rec.FieldsOmitted) > 0 {
		// The candidate row, item, and side values all come from view.
		fields = maps.Clone(fields)
		for _, name := range rec.FieldsOmitted {
			value, err := readIdentityValue(view, identitySideKey(name, rec.Tiebreak))
			if err != nil {
				return false, err
			}
			if value == nil {
				return false, storage.WrapReadError(errIdentityAttributeSideMissing)
			}
			fields[name] = string(value)
		}
	}
	if rec.FieldsOmittedTruncated {
		*fullChecks += 1
		tx, err := storage.ReadStoredTransaction(view, &op.Txid)
		if err != nil {
			return false, storage.WrapReadError(err)
		}
		checked, verdict := topics.CheckIdentityOutput(ctx, tx, op.Index)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if verdict.Kind != topics.Admit || checked == nil {
			return false, storage.WrapReadError(errIdentityAttributeSource)
		}
		fields = checked.Revealed
	}
	return a.matchesFields(fields), nil
}

func (a identityAttributes) matchesFields(fields map[string]string) bool {
	if a.anyShort != nil || a.anyWords != nil {
		// IdentityStorageManager.ts builds searchableAttributes from every
		// field except profilePhoto and icon.
		var values []string
		for _, name := range slices.Sorted(maps.Keys(fields)) {
			if name != "profilePhoto" && name != "icon" {
				values = append(values, fields[name])
			}
		}
		text := strings.Join(values, " ")
		if a.anyShort != nil {
			return a.anyShort.MatchString(text)
		}
		for _, word := range identityAttributeWords(text) {
			if _, ok := a.anyWords[foldIdentityWord(word)]; ok {
				return true
			}
		}
		return false
	}
	if a.userName != "" && fields["userName"] != a.userName {
		return false
	}
	for name, pattern := range a.fields {
		if !pattern.MatchString(fields[name]) {
			return false
		}
	}
	return true
}

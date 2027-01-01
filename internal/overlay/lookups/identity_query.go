package lookups

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/publicerr"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	identityBadExactCode                 = "bad_exact_query"
	identityBadExactMessage              = "invalid exact query"
	identityAttributesUnavailableCode    = "attributes_unavailable"
	identityAttributesUnavailableMessage = "attribute lookup unavailable"
	identityQueryTooBroadCode            = "query_too_broad"
	identityQueryTooBroadMessage         = "query too broad"
	identityMaxArray                     = 32
	identityMaxAttributes                = 16
	identityMaxAttributeName             = 50
	identityMaxAttributeValue            = 512
)

var (
	errIdentityBadExact              = publicerr.NewCoded(identityBadExactCode, http.StatusBadRequest, identityBadExactMessage)
	errIdentityAttributesUnavailable = publicerr.NewCoded(identityAttributesUnavailableCode, http.StatusBadRequest, identityAttributesUnavailableMessage)
	errIdentityQueryTooBroad         = publicerr.NewCoded(identityQueryTooBroadCode, http.StatusBadRequest, identityQueryTooBroadMessage)
	errIdentityMissingParameters     = &errclass.FixedClass{
		Class:   "lookup_query",
		Message: "One of the following params is missing: attribute, identityKey, certifier, or certificateType",
	}
)

type identitySelector uint8

const (
	identitySelectNone identitySelector = iota
	identitySelectSerial
	identitySelectSubject
	identitySelectCertifiers
	identitySelectOutpoint
)

type identityQuery struct {
	selector          identitySelector
	serial, subject   string
	types, certifiers []string
	outpoint          *transaction.Outpoint
	limit, offset     int64
}

type identityQueryMembers map[string]json.RawMessage

// IdentityLookupService.ts:50-77 defines the precedence and types.ts:20-28
// defines the canonical members. exactVersion, certifierKey and outpoint
// are Anvil extensions. The member map preserves presence and the last duplicate.
func decodeIdentityQuery(m identityQueryMembers) (identityQuery, error) {
	var q identityQuery
	if m == nil {
		return q, lookupguard.ErrLookupQuery
	}
	var err error
	switch {
	case m["serialNumber"] != nil:
		q.serial, err = m.optionalString("serialNumber")
		if err != nil || q.serial == "" {
			return q, err
		}
		q.selector = identitySelectSerial
	case m["attributes"] != nil:
		return q, m.attributes()
	case m["identityKey"] != nil:
		q.subject, err = m.optionalString("identityKey")
		if err != nil {
			return q, err
		}
		if m["certificateTypes"] != nil {
			q.types, err = m.stringArray("certificateTypes")
			if err != nil || len(q.types) == 0 {
				return q, err
			}
		}
		q.certifiers, err = m.certifierKeys()
		q.subject = strings.ToLower(q.subject)
		if err != nil || !isIdentityRecordKey(q.subject) {
			return q, err
		}
		q.selector = identitySelectSubject
	default:
		q.certifiers, err = m.certifierKeys()
		if err != nil {
			return q, err
		}
		if m["certifiers"] != nil || len(q.certifiers) != 0 {
			if len(q.certifiers) == 0 {
				return q, nil
			}
			q.selector = identitySelectCertifiers
			break
		}
		outpoint, err := m.optionalString("outpoint")
		if err != nil {
			return q, err
		}
		if outpoint == "" {
			return q, errIdentityMissingParameters
		}
		if len(outpoint) < 66 || outpoint[64] != '.' {
			return q, lookupguard.ErrLookupQuery
		}
		q.outpoint, err = parseOutpointString(outpoint)
		if err != nil {
			return q, err
		}
		q.selector = identitySelectOutpoint
	}

	q.limit, err = identityPageNumber(m["limit"], false)
	if err == nil {
		q.offset, err = identityPageNumber(m["offset"], true)
	}
	return q, err
}

func (m identityQueryMembers) optionalString(name string) (string, error) {
	var value string
	if raw := m[name]; raw != nil && json.Unmarshal(raw, &value) != nil {
		return "", lookupguard.ErrLookupQuery
	}
	return value, nil
}

func (m identityQueryMembers) stringArray(name string) ([]string, error) {
	if m[name] == nil {
		return nil, nil
	}
	var raw []json.RawMessage
	if !readIdentityMember(m[name], &raw) || len(raw) > identityMaxArray {
		return nil, lookupguard.ErrLookupQuery
	}
	values := make([]string, len(raw))
	for i, member := range raw {
		if !readIdentityMember(member, &values[i]) {
			return nil, lookupguard.ErrLookupQuery
		}
	}
	return values, nil
}

func (m identityQueryMembers) certifierKeys() ([]string, error) {
	keys, err := m.stringArray("certifiers")
	if err != nil {
		return nil, err
	}
	alias, err := m.optionalString("certifierKey")
	if err != nil {
		return nil, err
	}
	if alias != "" {
		keys = append(keys, alias)
	}
	for i, key := range keys {
		keys[i] = strings.ToLower(key)
	}
	return keys, nil
}

func (m identityQueryMembers) attributes() error {
	var members map[string]json.RawMessage
	if !readIdentityMember(m["attributes"], &members) || len(members) > identityMaxAttributes {
		return lookupguard.ErrLookupQuery
	}
	if len(members) == 0 {
		return nil
	}
	if _, err := m.certifierKeys(); err != nil {
		return err
	}
	values := make(map[string]string, len(members))
	for name, raw := range members {
		var value string
		if len(name) == 0 || len(name) > identityMaxAttributeName ||
			!readIdentityMember(raw, &value) || len(value) > identityMaxAttributeValue {
			return lookupguard.ErrLookupQuery
		}
		values[name] = strings.TrimFunc(value, identityQuerySpace)
	}
	if any, ok := values["any"]; ok {
		// One non-BMP rune occupies two UTF-16 units.
		first, size := utf8.DecodeRuneInString(any)
		if size == len(any) && first <= 0xffff {
			return nil
		}
		return errIdentityAttributesUnavailable
	}
	for _, value := range values {
		if value != "" {
			return errIdentityAttributesUnavailable
		}
	}
	return nil
}

// ECMAScript WhiteSpace and LineTerminator (IdentityStorageManager.ts:58-110).
func identityQuerySpace(r rune) bool {
	return r >= 0x2000 && r <= 0x200a ||
		strings.ContainsRune("\t\n\v\f\r \u00a0\u1680\u2028\u2029\u202f\u205f\u3000\ufeff", r)
}

// IdentityStorageManager.ts:157-167 applies a numeric limit > 0 and an
// offset >= 0. Anvil rejects active numbers outside the safe integer range.
func identityPageNumber(raw json.RawMessage, offset bool) (int64, error) {
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return 0, nil
	}
	// The enclosing object has already validated the JSON number syntax.
	value, _ := strconv.ParseFloat(string(raw), 64)
	if value < 0 || !offset && value == 0 {
		return 0, nil
	}
	if value > 1<<53-1 || math.Trunc(value) != value {
		return 0, lookupguard.ErrLookupQuery
	}
	return int64(value), nil
}

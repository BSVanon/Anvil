package lookups

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/BSVanon/Anvil/internal/handles"
)

const (
	identityReversePrefix    = identityV2Prefix + "rev:"
	identityBigPrefix        = identityV2Prefix + "big:"
	identityHandlePrefix     = identityV2Prefix + "hnd:"
	identityWithheldPrefix   = identityV2Prefix + "wth:"
	identityNotCurrentPrefix = identityV2Prefix + "nc:"
	identityTombstonePrefix  = identityPrefix + "gone:"
	identityHandleType       = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8=" // BRC-169 §4.5
)

type identityKeySet map[string][]byte

func identityDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func identitySideKey(name, suffix string) string {
	return identityBigPrefix + identityDigest(name) + ":" + suffix
}

func identityAttributePrefix(name, value string) string {
	return identityV2Prefix + "att:" + identityDigest(name+"\x00"+value) + ":"
}

func (keys identityKeySet) addV1(op *transaction.Outpoint, subject, certifier string) {
	if subject != "" {
		keys[string(identityHashKey(identityKeyIndexPrefix, subject, &op.Txid, op.Index))] = nil
	}
	if certifier != "" {
		keys[string(identityHashKey(identityCertIndexPrefix, certifier, &op.Txid, op.Index))] = nil
	}
}

func identityIndexKeys(op *transaction.Outpoint, rec identityRecordV2, body []byte, handle string) (identityKeySet, error) {
	order, err := identityOrderKey(rec.AdmittedAt, op)
	if err != nil {
		return nil, err
	}
	ok := string(order)
	keys := identityKeySet{
		identityItemPrefix + rec.Tiebreak:                                       body,
		identityV2Prefix + "sub:" + rec.IdentityKey + ":" + ok:                  nil,
		identityV2Prefix + "crt:" + rec.CertifierKey + ":" + ok:                 nil,
		identityV2Prefix + "ord:" + ok:                                          nil,
		identityV2Prefix + "ser:" + identityDigest(rec.SerialNumber) + ":" + ok: nil,
	}
	for name, value := range rec.Fields {
		keys[identityAttributePrefix(name, value)+ok] = nil
	}
	if handle != "" {
		keys[identityHandlePrefix+handle+":"+ok] = nil
	}
	keys.addV1(op, rec.IdentityKey, rec.CertifierKey)
	return keys, nil
}

func identityHandleDigest(rec identityRecordV2) string {
	if rec.CertType != identityHandleType {
		return ""
	}
	return identityHandleLookupDigest(rec.CertifierKey, rec.Fields["domain"], rec.Fields["handle"])
}

func identityHandleLookupDigest(certifier, rawDomain, rawHandle string) string {
	handle, err := handles.ParseHandle(rawHandle)
	if err != nil {
		return ""
	}
	domain, err := handles.ParseDomain(rawDomain)
	if err != nil {
		return ""
	}
	return identityDigest(certifier + "\x00" + identityHandleType + "\x00" + string(handle) + "\x00" + string(domain))
}

type identityReverse struct {
	Keys []string `json:"keys"`
	Gen  uint64   `json:"gen"`
}

func (keys identityKeySet) sorted() []string {
	out := make([]string, 0, len(keys))
	for key := range keys {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

func (keys identityKeySet) sameKeys(list []string) bool {
	if len(keys) != len(list) {
		return false
	}
	for _, key := range list {
		if _, ok := keys[key]; !ok {
			return false
		}
	}
	return true
}

// decodeIdentityReverse only returns keys if the entire list is valid. A
// readable generation can still be used when rebuilding a malformed list.
func decodeIdentityReverse(body []byte, suffix string) identityReverse {
	members, ok := identityJSONMembers(body)
	var rev identityReverse
	if !ok || !readIdentityMember(members["gen"], &rev.Gen) || rev.Gen == 0 {
		return identityReverse{}
	}
	var keys []string
	if !readIdentityMember(members["keys"], &keys) {
		return rev
	}
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if _, duplicate := seen[key]; duplicate || !isIdentityServingKey(key, suffix) {
			return rev
		}
		seen[key] = struct{}{}
	}
	if _, hasItem := seen[identityItemPrefix+suffix]; hasItem {
		rev.Keys = keys
	}
	return rev
}

// suffix is the canonical txid and decimal uint32 from the reverse row's
// outpoint. Stripping it leaves only the family and its selector/order fields.
func isIdentityServingKey(key, suffix string) bool {
	if _, _, mark := parseIdentityMarkKey(key); mark {
		return false
	}
	stem, ok := strings.CutSuffix(key, ":"+suffix)
	if !ok {
		return false
	}
	parts := strings.Split(stem, ":")
	if parts[0] != "lk_identity" {
		return false
	}
	switch len(parts) {
	case 2:
		return parts[1] == "item"
	case 3:
		return (parts[1] == "key" || parts[1] == "crt") && isIdentityRecordKey(parts[2])
	case 4:
		return parts[1] == "v2" && ((parts[2] == "ord" && isIdentityOrder(parts[3])) ||
			(parts[2] == "big" && isIdentityHex(parts[3], 64)))
	case 5:
		if parts[1] != "v2" || !isIdentityOrder(parts[4]) {
			return false
		}
		switch parts[2] {
		case "sub", "crt":
			return isIdentityRecordKey(parts[3])
		case "ser", "att", "hnd":
			return isIdentityHex(parts[3], 64)
		}
	}
	return false
}

func parseIdentityMarkKey(key string) (prefix, suffix string, ok bool) {
	if id, found := strings.CutPrefix(key, identityDirtyPrefix); found && isIdentityHex(id, 64) {
		return identityDirtyPrefix, id, true
	}
	for _, prefix := range [...]string{identityWithheldPrefix, identityNotCurrentPrefix, identityTombstonePrefix, identityUnresolvedPrefix} {
		suffix, found := strings.CutPrefix(key, prefix)
		if !found {
			continue
		}
		txid, index, _ := strings.Cut(suffix, ":")
		vout, err := strconv.ParseUint(index, 10, 32)
		if isIdentityHex(txid, 64) && err == nil && index == strconv.FormatUint(vout, 10) {
			return prefix, suffix, true
		}
		break
	}
	return "", "", false
}

func isIdentityOrder(s string) bool {
	return isIdentityHex(s, 16) && s[0] <= '7'
}

func isIdentityHex(s string, width int) bool {
	if len(s) != width {
		return false
	}
	for i := range s {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

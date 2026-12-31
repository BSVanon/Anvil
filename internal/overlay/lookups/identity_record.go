package lookups

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	identityRecordVersion = 2
	identityRecordRules   = 1
	identityFieldLimit    = 4096
	identityRecordLimit   = 65536
)

var (
	errIdentityRecordTooLarge = errors.New("identity record exceeds size limit")
	errIdentityOrderKey       = errors.New("invalid identity order key")
)

type identityRecordV2 struct {
	V                      int               `json:"v"`
	Rules                  int               `json:"rules"`
	IdentityKey            string            `json:"identity_key"`
	CertifierKey           string            `json:"certifier_key"`
	CertType               string            `json:"cert_type"`
	SerialNumber           string            `json:"serial_number"`
	RevocationOutpoint     string            `json:"revocation_outpoint"`
	Fields                 map[string]string `json:"fields"`
	FieldsOmitted          []string          `json:"fields_omitted"`
	FieldsOmittedTruncated bool              `json:"fields_omitted_truncated,omitempty"`
	AdmittedAt             int64             `json:"admitted_at"`
	Tiebreak               string            `json:"tiebreak"`
}

type identityOmittedField struct {
	name  string
	value string
}

// encodeIdentityRecord derives the stored record and its side values from the
// full set of revealed fields. It leaves the caller's field map untouched.
func encodeIdentityRecord(rec identityRecordV2) ([]byte, []identityOmittedField, error) {
	fields := rec.Fields
	rec.V, rec.Rules = identityRecordVersion, identityRecordRules
	rec.Fields = make(map[string]string, len(fields))
	rec.FieldsOmitted = []string{}
	rec.FieldsOmittedTruncated = false

	type fieldSize struct {
		name string
		size int
	}
	retained := make([]fieldSize, 0, len(fields))
	for name, value := range fields {
		encoded, err := marshalIdentityJSON(value)
		if err != nil {
			return nil, nil, err
		}
		if len(encoded) > identityFieldLimit {
			rec.FieldsOmitted = append(rec.FieldsOmitted, name)
			continue
		}
		rec.Fields[name] = value
		retained = append(retained, fieldSize{name, len(encoded)})
	}

	slices.SortFunc(retained, func(a, b fieldSize) int {
		if a.size != b.size {
			return b.size - a.size
		}
		return strings.Compare(b.name, a.name)
	})

	var body []byte
	var err error
	for dropped := 0; ; dropped++ {
		slices.Sort(rec.FieldsOmitted)
		body, err = marshalIdentityJSON(rec)
		if err != nil {
			return nil, nil, err
		}
		if len(body) <= identityRecordLimit {
			break
		}
		if dropped == len(retained) {
			body, err = trimIdentityOmittedNames(&rec)
			if err != nil {
				return nil, nil, err
			}
			break
		}
		name := retained[dropped].name
		delete(rec.Fields, name)
		rec.FieldsOmitted = append(rec.FieldsOmitted, name)
	}
	omitted := make([]identityOmittedField, 0, len(rec.FieldsOmitted))
	for _, name := range rec.FieldsOmitted {
		omitted = append(omitted, identityOmittedField{name, fields[name]})
	}
	return body, omitted, nil
}

func marshalIdentityJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return buf.Bytes()[:buf.Len()-1], nil // Encoder appends one newline.
}

func trimIdentityOmittedNames(rec *identityRecordV2) ([]byte, error) {
	names := rec.FieldsOmitted
	rec.FieldsOmitted = names[:0]
	rec.FieldsOmittedTruncated = true
	body, err := marshalIdentityJSON(rec)
	if err != nil {
		return nil, err
	}
	remaining := identityRecordLimit - len(body)
	if remaining < 0 {
		return nil, errIdentityRecordTooLarge
	}

	// The empty array is already in body. Each entry adds its exact JSON
	// string bytes and, after the first entry, a comma.
	for i, name := range names {
		encoded, err := marshalIdentityJSON(name)
		if err != nil {
			return nil, err
		}
		remaining -= len(encoded)
		if i > 0 {
			remaining--
		}
		if remaining < 0 {
			break
		}
		rec.FieldsOmitted = names[:i+1]
	}
	return marshalIdentityJSON(rec)
}

type identityRecordKind uint8

const (
	identityRecordUnreadable identityRecordKind = iota
	identityRecordV1Kind
	identityRecordV2Kind
)

type identityRecordRead struct {
	kind identityRecordKind
	v1   *identityRecord
	v2   *identityRecordV2
}

// decodeIdentityRecord takes the exact <txid>:<vout> suffix of the item key.
func decodeIdentityRecord(body []byte, itemOutpoint string) identityRecordRead {
	// Check the stored bytes before encoding/json can normalize strings (RFC 8259 §8.1).
	if !utf8.Valid(body) || hasIdentitySurrogateEscape(body) {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	op, ok := decodeItemKeyOutpoint([]byte(itemOutpoint), "")
	if !ok || string(itemKey("", &op.Txid, op.Index)) != itemOutpoint {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	members, ok := identityJSONMembers(body)
	if !ok {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	version, hasVersion := members["v"]
	if !hasVersion {
		if _, wrongCase := members["V"]; wrongCase {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
		return decodeLegacyIdentityRecord(members)
	}

	var rec identityRecordV2
	if !readIdentityMember(version, &rec.V) || rec.V != identityRecordVersion ||
		!readIdentityMember(members["rules"], &rec.Rules) ||
		!readIdentityMember(members["identity_key"], &rec.IdentityKey) ||
		!readIdentityMember(members["certifier_key"], &rec.CertifierKey) ||
		!readIdentityMember(members["cert_type"], &rec.CertType) ||
		!readIdentityMember(members["serial_number"], &rec.SerialNumber) ||
		!readIdentityMember(members["revocation_outpoint"], &rec.RevocationOutpoint) ||
		!readIdentityMember(members["admitted_at"], &rec.AdmittedAt) ||
		!readIdentityMember(members["tiebreak"], &rec.Tiebreak) {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	if rec.AdmittedAt < 0 || rec.Tiebreak != itemOutpoint ||
		!isIdentityRecordKey(rec.IdentityKey) || !isIdentityRecordKey(rec.CertifierKey) ||
		!isIdentityRevocationOutpoint(rec.RevocationOutpoint) {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	fields, ok := identityJSONMembers(members["fields"])
	if !ok {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	rec.Fields = make(map[string]string, len(fields))
	for name, raw := range fields {
		var value string
		if !readIdentityMember(raw, &value) {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
		rec.Fields[name] = value
	}
	var omitted []json.RawMessage
	if !readIdentityMember(members["fields_omitted"], &omitted) {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	rec.FieldsOmitted = make([]string, len(omitted))
	for i, raw := range omitted {
		var name string
		if !readIdentityMember(raw, &name) || (i > 0 && rec.FieldsOmitted[i-1] >= name) {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
		if _, inline := rec.Fields[name]; inline {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
		rec.FieldsOmitted[i] = name
	}
	if raw, present := members["fields_omitted_truncated"]; present {
		if len(rec.Fields) != 0 || !readIdentityMember(raw, &rec.FieldsOmittedTruncated) || !rec.FieldsOmittedTruncated {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
	}
	return identityRecordRead{kind: identityRecordV2Kind, v2: &rec}
}

func decodeLegacyIdentityRecord(members map[string]json.RawMessage) identityRecordRead {
	var rec identityRecord
	if !readIdentityMember(members["identity_key"], &rec.IdentityKey) ||
		!readIdentityMember(members["admitted_at"], &rec.AdmittedAt) {
		return identityRecordRead{kind: identityRecordUnreadable}
	}
	for name, dst := range map[string]*string{
		"certifier_key": &rec.CertifierKey,
		"cert_type":     &rec.CertType,
		"serial_number": &rec.SerialNumber,
	} {
		if raw, present := members[name]; present && !readIdentityMember(raw, dst) {
			return identityRecordRead{kind: identityRecordUnreadable}
		}
	}
	return identityRecordRead{kind: identityRecordV1Kind, v1: &rec}
}

// hasIdentitySurrogateEscape scans JSON strings for UTF-16 surrogate escapes
// (RFC 8259 §7 and §8.2). The encoder writes supplementary characters as UTF-8.
// JSON syntax validation stays with encoding/json.
func hasIdentitySurrogateEscape(body []byte) bool {
	inString := false
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '"':
			inString = !inString
		case '\\':
			if !inString {
				continue
			}
			i++
			if len(body)-i < 5 || body[i] != 'u' {
				continue
			}
			unit, err := strconv.ParseUint(string(body[i+1:i+5]), 16, 16)
			if err == nil && unit >= 0xD800 && unit <= 0xDFFF {
				return true
			}
			i += 4
		}
	}
	return false
}

// identityJSONMembers preserves exact member names and rejects duplicates
// before a struct or map decoder can overwrite one.
func identityJSONMembers(body []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	members := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || members[name] != nil {
			return nil, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		members[name] = raw
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return members, true
}

func readIdentityMember(raw json.RawMessage, dest any) bool {
	return len(raw) != 0 && !bytes.Equal(raw, []byte("null")) && json.Unmarshal(raw, dest) == nil
}

// isIdentityRecordKey checks the persisted spelling of a compressed key.
func isIdentityRecordKey(key string) bool {
	if len(key) != 66 || key[0] != '0' || (key[1] != '2' && key[1] != '3') {
		return false
	}
	for i := 2; i < len(key); i++ {
		c := key[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func isIdentityRevocationOutpoint(value string) bool {
	// Keep the certificate's spelling. The resolver rechecks the certificate.
	// The SDK parses the txid and vout but does not check the separator.
	if len(value) < 66 || value[64] != '.' {
		return false
	}
	_, err := transaction.OutpointFromString(value)
	return err == nil
}

func identityOrderKey(admittedAt int64, op *transaction.Outpoint) ([]byte, error) {
	if admittedAt < 0 || op == nil {
		return nil, errIdentityOrderKey
	}
	// The shared item-key encoding keeps the v3.10.3 lexical vout order.
	return itemKey(fmt.Sprintf("%016x:", math.MaxInt64-admittedAt), &op.Txid, op.Index), nil
}

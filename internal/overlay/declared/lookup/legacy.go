package lookup

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// CompatibilityMetadata returns the declaration's ordered legacy metadata for
// one stored output. ok is false for metadata=omit or a missing record.
func (s *LookupService) CompatibilityMetadata(outpoint *transaction.Outpoint) (metadata json.RawMessage, ok bool, err error) {
	if outpoint == nil || s.declaration.Lookup.Legacy.Metadata == "omit" {
		return nil, false, nil
	}
	encoded, err := storage.ReadResult(s.db.Get(s.primaryKey(outpoint.Txid, outpoint.Index), nil))
	if isNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	record, valid := decodePrimaryRecord(encoded, declared.PrimaryKey(outpoint.Txid, outpoint.Index))
	if !valid {
		return nil, false, errBadStore
	}
	var result bytes.Buffer
	result.WriteByte('{')
	written := false
	for _, field := range s.declaration.Lookup.Legacy.Fields {
		value, present := s.legacyField(outpoint, record, field)
		if !present && field.OmitIfAbsent {
			continue
		}
		if written {
			result.WriteByte(',')
		}
		name, _ := json.Marshal(field.Name)
		result.Write(name)
		result.WriteByte(':')
		if !present {
			result.WriteString("null")
		} else {
			result.Write(value)
		}
		written = true
	}
	result.WriteByte('}')
	return result.Bytes(), true, nil
}

// LegacyMetadata is an alias for compatibility adapters.
func (s *LookupService) LegacyMetadata(outpoint *transaction.Outpoint) (json.RawMessage, bool, error) {
	return s.CompatibilityMetadata(outpoint)
}

func (s *LookupService) legacyField(outpoint *transaction.Outpoint, record storedRecord, field declared.LegacyField) ([]byte, bool) {
	if field.Literal != nil {
		return encodeLiteral(*field.Literal), true
	}
	if field.Runtime != nil {
		switch *field.Runtime {
		case declared.LegacyRuntimeOutpoint:
			value := outpoint.Txid.String() + "_" + strconv.FormatUint(uint64(outpoint.Index), 10)
			encoded, _ := json.Marshal(value)
			return encoded, true
		case declared.LegacyRuntimeAdmissionTime:
			if record.AdmittedAt == nil {
				return nil, false
			}
			value := time.Unix(*record.AdmittedAt, 0).UTC().Format(time.RFC3339)
			encoded, _ := json.Marshal(value)
			return encoded, true
		}
	}
	value, present := captureValue(record, *field.Capture)
	if !present {
		return nil, false
	}
	return encodeConverted(value), true
}

func encodeLiteral(literal declared.TypedLiteral) []byte {
	switch {
	case literal.Hex != nil:
		encoded, _ := json.Marshal(strings.ToLower(*literal.Hex))
		return encoded
	case literal.Str != nil:
		encoded, _ := json.Marshal(*literal.Str)
		return encoded
	case literal.Num != nil:
		return []byte(literal.Num.String())
	default:
		return bytes.Clone(literal.JSON)
	}
}

func encodeConverted(value declared.ConvertedValue) []byte {
	switch value.Type {
	case "bytes", "pubkey":
		encoded, _ := json.Marshal(hex.EncodeToString(value.Bytes))
		return encoded
	case "utf8", "hex", "https_url", "p2pkh_address", "uint_text":
		encoded, _ := json.Marshal(value.Text)
		return encoded
	case "uint_le", "varint", "uint_string":
		if value.Uint == nil {
			return []byte("null")
		}
		return []byte(strconv.FormatUint(*value.Uint, 10))
	case "int":
		if value.Int == nil {
			return []byte("null")
		}
		return []byte(strconv.FormatInt(*value.Int, 10))
	case "json", "json_any", "typed_record", "wallet_protocol", "certificate":
		return bytes.Clone(value.JSON)
	default:
		return []byte("null")
	}
}

package admission

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	crypto "github.com/bsv-blockchain/go-sdk/primitives/hash"
)

func (e *evaluation) runChecks(rule declared.Rule, script scriptMatch, captures declared.Captures) (bool, error) {
	for _, check := range rule.Checks {
		if err := contextError(e.ctx); err != nil {
			return false, err
		}
		var ok bool
		var err error
		switch check.Op {
		case "eq":
			ok = checkEqual(check, captures)
		case "in":
			ok = checkIn(check, captures)
		case "range":
			ok = checkRange(check, captures)
		case "len":
			ok = checkLength(check, captures)
		case "present":
			ok = checkPresent(check, captures, false)
		case "exactly_one_present":
			ok = checkPresent(check, captures, true)
		case "hash160_eq":
			ok = checkHash160(check, captures)
		case "ascii_shape":
			ok = checkASCIIShape(check, captures)
		case "brc42_signature":
			ok, err = e.checkBRC42(check, script, captures)
		case "brc52_certificate":
			ok, err = e.checkBRC52(check, captures)
		default:
			return false, nil
		}
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func checkEqual(check declared.Check, captures declared.Captures) bool {
	left, present := capture(captures, check.A)
	if !present {
		return false
	}
	if check.B != nil {
		right, rightPresent := captures.Get(*check.B)
		return rightPresent && equalValues(left, right)
	}
	if check.Hex != nil {
		literal, err := hex.DecodeString(*check.Hex)
		return err == nil && bytes.Equal(valueBytes(left), literal)
	}
	if check.Str != nil {
		return valueText(left) == *check.Str
	}
	if check.Num != nil {
		literal, ok := numberFromJSON(*check.Num)
		value, valueOK := numberFromValue(left)
		return ok && valueOK && equalNumbers(value, literal)
	}
	return false
}

func checkIn(check declared.Check, captures declared.Captures) bool {
	value, present := capture(captures, check.A)
	if !present || check.Values == nil {
		return false
	}
	for _, candidate := range *check.Values {
		if candidate.String != nil && valueText(value) == *candidate.String {
			return true
		}
		if candidate.Number != nil {
			literal, ok := numberFromJSON(*candidate.Number)
			number, valueOK := numberFromValue(value)
			if ok && valueOK && equalNumbers(number, literal) {
				return true
			}
		}
	}
	return false
}

func checkRange(check declared.Check, captures declared.Captures) bool {
	value, present := capture(captures, check.A)
	if !present {
		return false
	}
	number, ok := numberFromValue(value)
	if !ok {
		return false
	}
	if check.Min != nil {
		minimum, valid := numberFromJSON(*check.Min)
		if !valid || compareNumbers(number, minimum) < 0 {
			return false
		}
	}
	if check.Max != nil {
		maximum, valid := numberFromJSON(*check.Max)
		if !valid || compareNumbers(number, maximum) > 0 {
			return false
		}
	}
	return true
}

func checkLength(check declared.Check, captures declared.Captures) bool {
	value, present := capture(captures, check.A)
	if !present {
		return false
	}
	length, ok := valueLength(value)
	if !ok {
		return false
	}
	if check.Min != nil {
		minimum, err := strconv.ParseUint(check.Min.String(), 10, 64)
		if err != nil || uint64(length) < minimum {
			return false
		}
	}
	if check.Max != nil {
		maximum, err := strconv.ParseUint(check.Max.String(), 10, 64)
		if err != nil || uint64(length) > maximum {
			return false
		}
	}
	return true
}

func checkPresent(check declared.Check, captures declared.Captures, exactlyOne bool) bool {
	if check.Of == nil {
		return false
	}
	count := 0
	for _, name := range *check.Of {
		if _, present := captures.Get(name); present {
			count++
		}
	}
	if exactlyOne {
		return count == 1
	}
	return count == len(*check.Of)
}

func checkHash160(check declared.Check, captures declared.Captures) bool {
	key, keyPresent := capture(captures, check.A)
	digest, digestPresent := capture(captures, check.B)
	if !keyPresent || !digestPresent {
		return false
	}
	keyBytes := valueBytes(key)
	digestBytes := valueBytes(digest)
	return len(keyBytes) == 33 && len(digestBytes) == 20 && bytes.Equal(crypto.Hash160(keyBytes), digestBytes)
}

func checkASCIIShape(check declared.Check, captures declared.Captures) bool {
	value, present := capture(captures, check.A)
	if !present {
		return false
	}
	data := valueBytes(value)
	if value.Type == "utf8" {
		data = []byte(value.Text)
	}
	if check.Class != nil {
		return check.LenMin != nil && check.LenMax != nil && uint64(len(data)) >= *check.LenMin && uint64(len(data)) <= *check.LenMax && asciiClass(data, *check.Class)
	}
	if check.Segments == nil {
		return false
	}
	position := 0
	for index, segment := range *check.Segments {
		if segment.Literal != nil {
			literal := []byte(*segment.Literal)
			if position+len(literal) > len(data) || !bytes.Equal(data[position:position+len(literal)], literal) {
				return false
			}
			position += len(literal)
			continue
		}
		if segment.Class == nil || segment.LenMin == nil || segment.LenMax == nil {
			return false
		}
		length := *segment.LenMin
		if index == len(*check.Segments)-1 {
			length = uint64(len(data) - position)
		}
		if length < *segment.LenMin || length > *segment.LenMax || length > uint64(len(data)-position) {
			return false
		}
		end := position + int(length)
		if !asciiClass(data[position:end], *segment.Class) {
			return false
		}
		position = end
	}
	return position == len(data)
}

func asciiClass(data []byte, class string) bool {
	for _, char := range data {
		switch class {
		case "hex":
			if !('0' <= char && char <= '9' || 'A' <= char && char <= 'F' || 'a' <= char && char <= 'f') {
				return false
			}
		case "decimal":
			if char < '0' || char > '9' {
				return false
			}
		case "upper_alnum":
			if !(char >= 'A' && char <= 'Z' || char >= '0' && char <= '9') {
				return false
			}
		case "alnum":
			if !(char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9') {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func capture(captures declared.Captures, name *string) (declared.ConvertedValue, bool) {
	if name == nil {
		return declared.ConvertedValue{}, false
	}
	return captures.Get(*name)
}

func equalValues(left, right declared.ConvertedValue) bool {
	leftNumber, leftNumeric := numberFromValue(left)
	rightNumber, rightNumeric := numberFromValue(right)
	if leftNumeric || rightNumeric {
		return leftNumeric && rightNumeric && equalNumbers(leftNumber, rightNumber)
	}
	if left.Type != right.Type {
		return false
	}
	switch left.Type {
	case "bytes", "pubkey", "hex":
		return bytes.Equal(left.Bytes, right.Bytes)
	case "utf8", "https_url", "p2pkh_address", "uint_text":
		return left.Text == right.Text
	default:
		return bytes.Equal(left.JSON, right.JSON)
	}
}

func valueBytes(value declared.ConvertedValue) []byte {
	switch value.Type {
	case "bytes", "pubkey", "hex":
		return value.Bytes
	case "utf8", "https_url", "p2pkh_address", "uint_text":
		return []byte(value.Text)
	default:
		return value.JSON
	}
}

func valueText(value declared.ConvertedValue) string { return value.Text }

func valueLength(value declared.ConvertedValue) (int, bool) {
	if number, ok := numberFromValue(value); ok {
		if number.negative {
			return len(strconv.FormatInt(number.signed, 10)), true
		}
		return len(strconv.FormatUint(number.unsigned, 10)), true
	}
	switch value.Type {
	case "bytes", "pubkey", "hex":
		return len(value.Bytes), true
	case "utf8", "https_url", "p2pkh_address", "uint_text":
		return len(value.Text), true
	case "json", "json_any", "typed_record", "wallet_protocol", "certificate":
		return len(value.JSON), true
	default:
		return 0, false
	}
}

type integer struct {
	negative bool
	signed   int64
	unsigned uint64
}

func numberFromValue(value declared.ConvertedValue) (integer, bool) {
	if value.Int != nil {
		if *value.Int < 0 {
			return integer{negative: true, signed: *value.Int}, true
		}
		return integer{unsigned: uint64(*value.Int)}, true
	}
	if value.Uint != nil {
		return integer{unsigned: *value.Uint}, true
	}
	return integer{}, false
}

func numberFromJSON(value json.Number) (integer, bool) {
	text := value.String()
	if len(text) != 0 && text[0] == '-' {
		parsed, err := strconv.ParseInt(text, 10, 64)
		return integer{negative: parsed < 0, signed: parsed}, err == nil
	}
	parsed, err := strconv.ParseUint(text, 10, 64)
	return integer{unsigned: parsed}, err == nil
}

func equalNumbers(left, right integer) bool { return compareNumbers(left, right) == 0 }

func compareNumbers(left, right integer) int {
	if left.negative != right.negative {
		if left.negative {
			return -1
		}
		return 1
	}
	if left.negative {
		if left.signed < right.signed {
			return -1
		}
		if left.signed > right.signed {
			return 1
		}
		return 0
	}
	if left.unsigned < right.unsigned {
		return -1
	}
	if left.unsigned > right.unsigned {
		return 1
	}
	return 0
}

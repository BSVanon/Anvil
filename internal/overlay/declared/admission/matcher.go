package admission

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
)

type scriptMatch struct {
	fields     [][]byte
	slots      map[string][]byte
	lockingKey []byte
}

func matchScript(script []byte, form declared.Script) (scriptMatch, bool) {
	switch {
	case form.PushDrop != nil:
		return matchPushDrop(script, *form.PushDrop)
	case form.OpReturn != nil:
		return matchOpReturn(script, *form.OpReturn)
	case form.Template != nil:
		slots, ok := matchTemplate(script, *form.Template, false)
		return scriptMatch{slots: slots}, ok
	default:
		return scriptMatch{}, false
	}
}

func matchPushDrop(scriptBytes []byte, form declared.FieldScript) (scriptMatch, bool) {
	lockingScript := script.Script(scriptBytes)
	if pushDropUsesNegateField(lockingScript) {
		return scriptMatch{}, false
	}
	decoded := pushdrop.Decode(&lockingScript)
	if decoded == nil || decoded.LockingPublicKey == nil || len(decoded.Fields) < form.FieldsMin || len(decoded.Fields) > form.FieldsMax {
		return scriptMatch{}, false
	}
	return scriptMatch{
		fields:     decoded.Fields,
		lockingKey: decoded.LockingPublicKey.Compressed(),
	}, true
}

func pushDropUsesNegateField(lockingScript script.Script) bool {
	chunks, err := lockingScript.Chunks()
	if err != nil {
		return false
	}
	for i := 2; i < len(chunks); i++ {
		if chunks[i].Op == script.Op1NEGATE {
			return true
		}
		if i+1 < len(chunks) && (chunks[i+1].Op == script.OpDROP || chunks[i+1].Op == script.Op2DROP) {
			break
		}
	}
	return false
}

func matchOpReturn(script []byte, form declared.OpReturnScript) (scriptMatch, bool) {
	position := 0
	if len(script) >= 2 && script[0] == 0x00 && script[1] == 0x6a {
		position = 2
	} else if len(script) >= 1 && script[0] == 0x6a && form.Safe != nil && !*form.Safe {
		position = 1
	} else {
		return scriptMatch{}, false
	}
	fields := make([][]byte, 0, form.FieldsMax)
	trailing := form.Trailing
	if trailing == "" {
		trailing = "refuse"
	}
	extraFields := form.ExtraFields
	if extraFields == "" {
		extraFields = "refuse"
	}
	for position < len(script) {
		if len(fields) == form.FieldsMax && extraFields == "ignore" {
			break
		}
		field, next, ok := readOpReturnPush(script, position)
		if !ok {
			if trailing == "stop_at_nonpush" {
				break
			}
			return scriptMatch{}, false
		}
		fields = append(fields, field)
		position = next
		if len(fields) > form.FieldsMax {
			return scriptMatch{}, false
		}
	}
	if len(fields) < form.FieldsMin || len(fields) > form.FieldsMax {
		return scriptMatch{}, false
	}
	return scriptMatch{fields: fields}, true
}

func readOpReturnPush(script []byte, position int) ([]byte, int, bool) {
	opcode := script[position]
	position++
	switch {
	case opcode == 0:
		return []byte{}, position, true
	case opcode >= 1 && opcode <= 0x4b:
		return readPayload(script, position, uint64(opcode))
	case opcode == 0x4c:
		if position >= len(script) {
			return nil, position, false
		}
		length := uint64(script[position])
		return readPayload(script, position+1, length)
	case opcode == 0x4d:
		if position+2 > len(script) {
			return nil, position, false
		}
		length := uint64(binary.LittleEndian.Uint16(script[position:]))
		return readPayload(script, position+2, length)
	default:
		return nil, position, false
	}
}

func matchTemplate(input []byte, template declared.TemplateScript, nested bool) (map[string][]byte, bool) {
	position := 0
	slots := make(map[string][]byte)
	for _, part := range template.Parts {
		switch {
		case part.Hex != nil:
			literal, err := hex.DecodeString(*part.Hex)
			if err != nil || position+len(literal) > len(input) || !bytes.Equal(input[position:position+len(literal)], literal) {
				return nil, false
			}
			position += len(literal)
		case part.Raw != nil:
			if part.Len == nil || *part.Len > uint64(len(input)-position) {
				return nil, false
			}
			end := position + int(*part.Len)
			slots[*part.Raw] = input[position:end]
			position = end
		case part.Push != nil:
			value, next, ok := readTemplatePush(input, position, part.Encoding)
			if !ok || !lengthMatches(uint64(len(value)), part) {
				return nil, false
			}
			slots[*part.Push] = value
			position = next
		case part.VarintPush != nil && nested:
			value, next, ok := readVarintPush(input, position)
			if !ok || !lengthMatches(uint64(len(value)), part) {
				return nil, false
			}
			slots[*part.VarintPush] = value
			position = next
		default:
			return nil, false
		}
	}
	if template.Trailing != "any" && position != len(input) {
		return nil, false
	}
	return slots, true
}

func readTemplatePush(input []byte, position int, encoding string) ([]byte, int, bool) {
	if position >= len(input) {
		return nil, position, false
	}
	opcode := input[position]
	start := position
	position++
	var value []byte
	var next int
	var ok bool
	switch {
	case opcode == 0:
		value, next, ok = []byte{}, position, true
	case opcode >= 0x51 && opcode <= 0x60:
		value, next, ok = []byte{opcode - 0x50}, position, true
	case opcode >= 1 && opcode <= 0x4b:
		value, next, ok = readPayload(input, position, uint64(opcode))
	case opcode == 0x4c:
		if position >= len(input) {
			return nil, position, false
		}
		value, next, ok = readPayload(input, position+1, uint64(input[position]))
	case opcode == 0x4d:
		if position+2 > len(input) {
			return nil, position, false
		}
		value, next, ok = readPayload(input, position+2, uint64(binary.LittleEndian.Uint16(input[position:])))
	case opcode == 0x4e:
		if position+4 > len(input) {
			return nil, position, false
		}
		value, next, ok = readPayload(input, position+4, uint64(binary.LittleEndian.Uint32(input[position:])))
	default:
		return nil, position, false
	}
	if !ok || encoding == "any" {
		return value, next, ok
	}
	if encoding == "" {
		encoding = "minimal"
	}
	return value, next, encoding == "minimal" && minimalPushOpcode(value) == input[start]
}

func minimalPushOpcode(value []byte) byte {
	switch {
	case len(value) == 0:
		return 0
	case len(value) == 1 && value[0] >= 1 && value[0] <= 16:
		return 0x50 + value[0]
	case len(value) <= 0x4b:
		return byte(len(value))
	case len(value) <= 0xff:
		return 0x4c
	case len(value) <= 0xffff:
		return 0x4d
	default:
		return 0x4e
	}
}

func readVarintPush(input []byte, position int) ([]byte, int, bool) {
	if position >= len(input) {
		return nil, position, false
	}
	first := input[position]
	position++
	if first < 0xfd {
		return readPayload(input, position, uint64(first))
	}
	if first != 0xfd || position+2 > len(input) {
		return nil, position, false
	}
	return readPayload(input, position+2, uint64(binary.LittleEndian.Uint16(input[position:])))
}

func readPayload(input []byte, position int, length uint64) ([]byte, int, bool) {
	if length > uint64(len(input)-position) {
		return nil, position, false
	}
	end := position + int(length)
	return input[position:end], end, true
}

func lengthMatches(length uint64, part declared.TemplatePart) bool {
	if part.Len != nil {
		return length == *part.Len
	}
	minimum := uint64(0)
	if part.LenMin != nil {
		minimum = *part.LenMin
	}
	return part.LenMax != nil && length >= minimum && length <= *part.LenMax
}

func opReturnFramed(script []byte) bool {
	return len(script) != 0 && script[0] == 0x6a || len(script) >= 2 && script[0] == 0 && script[1] == 0x6a
}

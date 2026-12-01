package declared

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

type recordValue struct {
	text    string
	integer int64
	number  *json.Number
	raw     json.RawMessage
}

func convertTypedRecord(capture Capture, memberMatch MemberMatch, source []byte) (json.RawMessage, error) {
	if !utf8.Valid(source) {
		return nil, conversionFailure("typed_record")
	}
	trimmed := bytes.TrimSpace(source)
	values := make([]recordValue, len(capture.Fields))
	if bytes.Equal(trimmed, []byte("null")) {
		return marshalTypedRecord(capture.Fields, values)
	}
	dec := json.NewDecoder(bytes.NewReader(source))
	dec.UseNumber()
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, conversionFailure("typed_record")
	}
	for dec.More() {
		memberToken, err := dec.Token()
		if err != nil {
			return nil, conversionFailure("typed_record")
		}
		member, ok := memberToken.(string)
		if !ok {
			return nil, conversionFailure("typed_record")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, conversionFailure("typed_record")
		}
		for i, field := range capture.Fields {
			if memberMatch.Matches(member, field.Name) {
				if err := applyRecordMember(&values[i], field.Type, raw); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, conversionFailure("typed_record")
	}
	if err := expectEOF(dec); err != nil {
		return nil, conversionFailure("typed_record")
	}
	return marshalTypedRecord(capture.Fields, values)
}

func applyRecordMember(value *recordValue, typ string, raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if typ == "raw" {
			value.raw = json.RawMessage("null")
		}
		return nil
	}
	switch typ {
	case "string":
		if err := json.Unmarshal(raw, &value.text); err != nil {
			return conversionFailure("typed_record")
		}
	case "int64":
		var number json.Number
		if err := decodeStrict(raw, &number); err != nil || !validIntegerSyntax(number.String()) {
			return conversionFailure("typed_record")
		}
		integer, err := strconv.ParseInt(number.String(), 10, 64)
		if err != nil {
			return conversionFailure("typed_record")
		}
		value.integer = integer
	case "number":
		var number json.Number
		if len(trimmed) > 0 && trimmed[0] == '"' {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return conversionFailure("typed_record")
			}
			number = json.Number(text)
		} else if err := decodeStrict(raw, &number); err != nil {
			return conversionFailure("typed_record")
		}
		if len(number.String()) > maxCaptureJSON || !validJSONNumberLiteral(number.String()) {
			return conversionFailure("typed_record")
		}
		value.number = &number
	case "raw":
		value.raw = bytes.Clone(trimmed)
	default:
		return conversionFailure("typed_record")
	}
	return nil
}

func validJSONNumberLiteral(value string) bool {
	if value == "" {
		return false
	}
	i := 0
	if value[i] == '-' {
		i++
		if i == len(value) {
			return false
		}
	}
	if value[i] == '0' {
		i++
	} else if value[i] >= '1' && value[i] <= '9' {
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(value) && value[i] == '.' {
		i++
		start := i
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	if i < len(value) && (value[i] == 'e' || value[i] == 'E') {
		i++
		if i < len(value) && (value[i] == '+' || value[i] == '-') {
			i++
		}
		start := i
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	return i == len(value)
}

func marshalTypedRecord(fields []TypedRecordField, values []recordValue) (json.RawMessage, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			out.WriteByte(',')
		}
		name, _ := json.Marshal(field.Name)
		out.Write(name)
		out.WriteByte(':')
		value := values[i]
		switch field.Type {
		case "string":
			encoded, _ := json.Marshal(value.text)
			out.Write(encoded)
		case "int64":
			out.WriteString(strconv.FormatInt(value.integer, 10))
		case "number":
			if value.number == nil {
				out.WriteString("null")
			} else {
				out.WriteString(value.number.String())
			}
		case "raw":
			if value.raw == nil {
				out.WriteString("null")
			} else {
				out.Write(value.raw)
			}
		default:
			return nil, conversionFailure("typed_record")
		}
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

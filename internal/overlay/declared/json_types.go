package declared

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
)

// UnmarshalJSON keeps max_tx_beef_bytes optional while giving a wrong JSON
// type the same stable grammar location as validation failures.
func (a *Admission) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) == nil {
		if raw, present := members["scan"]; present {
			raw = bytes.TrimSpace(raw)
			if len(raw) == 0 || raw[0] != '"' {
				return validationRoot().at("admission", "scan").fail(CodeInvalid, "admission.scan must be a string")
			}
		}
		if raw, present := members["admit_on"]; present {
			raw = bytes.TrimSpace(raw)
			if len(raw) == 0 || raw[0] != '"' {
				return validationRoot().at("admission", "admit_on").fail(CodeInvalid, "admission.admit_on must be a string")
			}
		}
	}
	var wire struct {
		Scan           string          `json:"scan"`
		AdmitOn        string          `json:"admit_on,omitempty"`
		MaxTxBEEFBytes json.RawMessage `json:"max_tx_beef_bytes,omitempty"`
		Rules          []Rule          `json:"rules"`
		SpentInputs    string          `json:"spent_inputs"`
	}
	if err := decodeStrict(data, &wire); err != nil {
		return atLocation(err, "admission")
	}
	*a = Admission{
		Scan: wire.Scan, AdmitOn: wire.AdmitOn, Rules: wire.Rules,
		SpentInputs: wire.SpentInputs,
	}
	if len(wire.MaxTxBEEFBytes) == 0 {
		return nil
	}
	raw := bytes.TrimSpace(wire.MaxTxBEEFBytes)
	if len(raw) == 0 || raw[0] < '0' || raw[0] > '9' || !validIntegerSyntax(string(raw)) {
		return validationRoot().at("admission", "max_tx_beef_bytes").fail(CodeInvalid, "admission.max_tx_beef_bytes must be an integer")
	}
	value, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return validationRoot().at("admission", "max_tx_beef_bytes").fail(CodeInvalid, "admission.max_tx_beef_bytes must be an integer")
	}
	a.MaxTxBEEFBytes = &value
	return nil
}

func (f *FieldScript) UnmarshalJSON(data []byte) error {
	var wire struct {
		FieldsMin *int `json:"fields_min"`
		FieldsMax *int `json:"fields_max"`
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	if wire.FieldsMin != nil {
		f.FieldsMin, f.fieldsMinSet = *wire.FieldsMin, true
	}
	if wire.FieldsMax != nil {
		f.FieldsMax, f.fieldsMaxSet = *wire.FieldsMax, true
	}
	return nil
}

func (o *OpReturnScript) UnmarshalJSON(data []byte) error {
	var wire struct {
		Safe        *bool  `json:"safe"`
		FieldsMin   *int   `json:"fields_min"`
		FieldsMax   *int   `json:"fields_max"`
		Trailing    string `json:"trailing,omitempty"`
		ExtraFields string `json:"extra_fields,omitempty"`
	}
	if err := decodeStrict(data, &wire); err != nil {
		return err
	}
	o.Safe = wire.Safe
	o.Trailing = wire.Trailing
	o.ExtraFields = wire.ExtraFields
	if wire.FieldsMin != nil {
		o.FieldsMin, o.fieldsMinSet = *wire.FieldsMin, true
	}
	if wire.FieldsMax != nil {
		o.FieldsMax, o.fieldsMaxSet = *wire.FieldsMax, true
	}
	return nil
}

func (c *CaptureSet) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	first, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := first.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("captures must be an object")
	}
	ordered := make(CaptureSet, 0)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return err
		}
		name, ok := keyToken.(string)
		if !ok {
			return fmt.Errorf("capture name must be a string")
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var capture Capture
		if err := decodeStrict(raw, &capture); err != nil {
			return fmt.Errorf("capture %q: %w", name, err)
		}
		ordered = append(ordered, NamedCapture{Name: name, Capture: capture})
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if err := expectEOF(dec); err != nil {
		return err
	}
	*c = ordered
	return nil
}

func (c CaptureSet) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, named := range c {
		if i > 0 {
			out.WriteByte(',')
		}
		name, err := json.Marshal(named.Name)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(named.Capture)
		if err != nil {
			return nil, err
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func (p *PathElement) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return io.ErrUnexpectedEOF
	}
	if bytes.Equal(data, []byte("null")) {
		return fmt.Errorf("json_path element must be a string or integer")
	}
	if data[0] == '"' {
		var key string
		if err := json.Unmarshal(data, &key); err != nil {
			return err
		}
		*p = PathElement{Key: &key}
		return nil
	}
	var index int
	if err := decodeStrict(data, &index); err != nil {
		return fmt.Errorf("json_path element must be a string or integer: %w", err)
	}
	*p = PathElement{Index: &index}
	return nil
}

func (p PathElement) MarshalJSON() ([]byte, error) {
	if p.Key != nil && p.Index == nil {
		return json.Marshal(*p.Key)
	}
	if p.Index != nil && p.Key == nil {
		return json.Marshal(*p.Index)
	}
	return nil, fmt.Errorf("path element must select exactly one key or index")
}

func (s *Scalar) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return io.ErrUnexpectedEOF
	}
	if data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*s = Scalar{String: &value}
		return nil
	}
	var number json.Number
	if err := decodeStrict(data, &number); err != nil {
		return fmt.Errorf("literal must be a string or number: %w", err)
	}
	if !validIntegerSyntax(number.String()) {
		return fmt.Errorf("literal must be a string or number")
	}
	*s = Scalar{Number: &number}
	return nil
}

func (s Scalar) MarshalJSON() ([]byte, error) {
	if s.String != nil && s.Number == nil {
		return json.Marshal(*s.String)
	}
	if s.Number != nil && s.String == nil {
		return []byte(s.Number.String()), nil
	}
	return nil, fmt.Errorf("literal must select exactly one string or number")
}

func (p *ProtocolLiteral) UnmarshalJSON(data []byte) error {
	var tuple []json.RawMessage
	if err := decodeStrict(data, &tuple); err != nil {
		return fmt.Errorf("protocol literal must be a two-element array: %w", err)
	}
	if len(tuple) != 2 {
		return fmt.Errorf("protocol literal must have two elements")
	}
	var level int
	var name string
	if err := decodeStrict(tuple[0], &level); err != nil {
		return fmt.Errorf("protocol security level must be an integer")
	}
	if err := decodeStrict(tuple[1], &name); err != nil {
		return fmt.Errorf("protocol name must be a string")
	}
	*p = ProtocolLiteral{SecurityLevel: level, Name: name}
	return nil
}

func (p ProtocolLiteral) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]any{p.SecurityLevel, p.Name})
}

func (c *CounterpartyRef) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		if value != "anyone" {
			return fmt.Errorf("counterparty string must be %q", "anyone")
		}
		*c = CounterpartyRef{Anyone: true}
		return nil
	}
	var object struct {
		Capture string `json:"capture"`
	}
	if err := decodeStrict(data, &object); err != nil {
		return fmt.Errorf("counterparty must be %q or a capture: %w", "anyone", err)
	}
	*c = CounterpartyRef{Capture: object.Capture}
	return nil
}

func (c CounterpartyRef) MarshalJSON() ([]byte, error) {
	if c.Anyone && c.Capture == "" {
		return json.Marshal("anyone")
	}
	if !c.Anyone && c.Capture != "" {
		return json.Marshal(struct {
			Capture string `json:"capture"`
		}{Capture: c.Capture})
	}
	return nil, fmt.Errorf("counterparty must select anyone or one capture")
}

package declared

import "encoding/json"

// Declaration is one complete topic-manager and lookup-service pair.
type Declaration struct {
	AnvilTopic    int         `json:"anvil_topic"`
	MemberMatch   MemberMatch `json:"member_match,omitempty"`
	Mode          Mode        `json:"mode,omitempty"`
	Manager       string      `json:"manager"`
	Service       string      `json:"service"`
	Version       string      `json:"version"`
	Documentation string      `json:"documentation"`
	Metadata      Metadata    `json:"metadata"`
	Admission     Admission   `json:"admission"`
	Lookup        Lookup      `json:"lookup"`
}

// Metadata is the canonical overlay metadata returned to clients.
type Metadata struct {
	Name             string  `json:"name"`
	ShortDescription string  `json:"shortDescription"`
	IconURL          *string `json:"iconURL,omitempty"`
	Version          *string `json:"version,omitempty"`
	InformationURL   *string `json:"informationURL,omitempty"`
}

// Admission controls output scanning, rule alternatives, and spent inputs.
type Admission struct {
	Scan           string  `json:"scan"`
	AdmitOn        string  `json:"admit_on,omitempty"`
	MaxTxBEEFBytes *uint64 `json:"max_tx_beef_bytes,omitempty"`
	Rules          []Rule  `json:"rules"`
	SpentInputs    string  `json:"spent_inputs"`
}

// Rule is one admission alternative.
type Rule struct {
	Name     string     `json:"name"`
	Script   Script     `json:"script"`
	Satoshis *Satoshis  `json:"satoshis,omitempty"`
	Captures CaptureSet `json:"captures"`
	Checks   []Check    `json:"checks"`
	Admit    Admit      `json:"admit"`
}

// Script selects exactly one script matcher.
type Script struct {
	PushDrop *FieldScript    `json:"pushdrop,omitempty"`
	OpReturn *OpReturnScript `json:"op_return,omitempty"`
	Template *TemplateScript `json:"template,omitempty"`
}

// FieldScript bounds the fields exposed by PushDrop.
type FieldScript struct {
	FieldsMin    int `json:"fields_min"`
	FieldsMax    int `json:"fields_max"`
	fieldsMinSet bool
	fieldsMaxSet bool
}

// OpReturnScript bounds data pushes after OP_RETURN framing.
type OpReturnScript struct {
	Safe         *bool  `json:"safe"`
	FieldsMin    int    `json:"fields_min"`
	FieldsMax    int    `json:"fields_max"`
	Trailing     string `json:"trailing,omitempty"`
	ExtraFields  string `json:"extra_fields,omitempty"`
	fieldsMinSet bool
	fieldsMaxSet bool
}

// TemplateScript is a deterministic sequence of literal, push, and raw parts.
type TemplateScript struct {
	Parts    []TemplatePart `json:"parts"`
	Trailing string         `json:"trailing,omitempty"`
}

// TemplatePart selects one literal, minimally encoded push, or raw-byte slot.
type TemplatePart struct {
	Hex        *string `json:"hex,omitempty"`
	Push       *string `json:"push,omitempty"`
	Raw        *string `json:"raw,omitempty"`
	VarintPush *string `json:"varint_push,omitempty"`
	Encoding   string  `json:"encoding,omitempty"`
	Len        *uint64 `json:"len,omitempty"`
	LenMin     *uint64 `json:"len_min,omitempty"`
	LenMax     *uint64 `json:"len_max,omitempty"`
}

// Satoshis is either an equality or inclusive range constraint.
type Satoshis struct {
	Eq  *uint64 `json:"eq,omitempty"`
	Min *uint64 `json:"min,omitempty"`
	Max *uint64 `json:"max,omitempty"`
}

// NamedCapture preserves capture declaration order from the JSON object.
type NamedCapture struct {
	Name    string
	Capture Capture
}

// CaptureSet is an ordered JSON object of capture name to capture definition.
type CaptureSet []NamedCapture

// Capture extracts and converts one source value.
type Capture struct {
	From      CaptureSource      `json:"from"`
	Type      string             `json:"type"`
	Fields    []TypedRecordField `json:"fields,omitempty"`
	Len       *uint64            `json:"len,omitempty"`
	LenMin    *uint64            `json:"len_min,omitempty"`
	LenMax    *uint64            `json:"len_max,omitempty"`
	Optional  bool               `json:"optional,omitempty"`
	Default   *TypedLiteral      `json:"default,omitempty"`
	Normalize string             `json:"normalize,omitempty"`
	// LeadingZeros is required for uint_string and uint_text: allow or refuse.
	LeadingZeros string `json:"leading_zeros,omitempty"`
}

// DelimitedCapture selects the first bounded byte range including its markers.
type DelimitedCapture struct {
	StartHex string `json:"start_hex"`
	EndHex   string `json:"end_hex"`
	MaxScan  uint64 `json:"max_scan"`
	// Search is required: bytes or hex_text.
	Search string `json:"search"`
}

// TypedRecordField declares one Go-struct-like JSON field.
type TypedRecordField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// CaptureSource selects one field, slot, key, amount, or earlier capture.
type CaptureSource struct {
	Field          *int              `json:"field,omitempty"`
	Slot           *string           `json:"slot,omitempty"`
	LockingKey     *bool             `json:"locking_key,omitempty"`
	Satoshis       *bool             `json:"satoshis,omitempty"`
	Script         *bool             `json:"script,omitempty"`
	AdmitIndex     *bool             `json:"admit_index,omitempty"`
	Literal        *Scalar           `json:"literal,omitempty"`
	Capture        *string           `json:"capture,omitempty"`
	Range          *[]int            `json:"range,omitempty"`
	JSONPath       *JSONPath         `json:"json_path,omitempty"`
	NestedTemplate *TemplateScript   `json:"nested_template,omitempty"`
	Delimited      *DelimitedCapture `json:"delimited,omitempty"`
}

// JSONPath is an object-key/array-index path into an earlier JSON capture.
type JSONPath []PathElement

// PathElement is exactly one string key or non-negative array index.
type PathElement struct {
	Key   *string
	Index *int
}

// Scalar is a JSON string or number used by literal checks.
type Scalar struct {
	String *string
	Number *json.Number
}

// TypedLiteral is exactly one explicitly typed constant.
type TypedLiteral struct {
	Hex  *string         `json:"hex,omitempty"`
	Str  *string         `json:"str,omitempty"`
	Num  *json.Number    `json:"num,omitempty"`
	JSON json.RawMessage `json:"json,omitempty"`
}

package declared

import "encoding/json"

// Check is a tagged union. Validation restricts fields according to Op.
type Check struct {
	Op                      string            `json:"op"`
	A                       *string           `json:"a,omitempty"`
	B                       *string           `json:"b,omitempty"`
	Hex                     *string           `json:"hex,omitempty"`
	Str                     *string           `json:"str,omitempty"`
	Num                     *json.Number      `json:"num,omitempty"`
	Values                  *[]Scalar         `json:"values,omitempty"`
	Min                     *json.Number      `json:"min,omitempty"`
	Max                     *json.Number      `json:"max,omitempty"`
	Of                      *[]string         `json:"of,omitempty"`
	Protocol                *ProtocolRef      `json:"protocol,omitempty"`
	KeyID                   *StringRef        `json:"key_id,omitempty"`
	Counterparty            *CounterpartyRef  `json:"counterparty,omitempty"`
	Data                    *SignedFieldRange `json:"data,omitempty"`
	Signature               *string           `json:"signature,omitempty"`
	DerivedKeyEqualsLocking *bool             `json:"derived_key_equals_locking_key,omitempty"`
	Class                   *string           `json:"class,omitempty"`
	LenMin                  *uint64           `json:"len_min,omitempty"`
	LenMax                  *uint64           `json:"len_max,omitempty"`
	Segments                *[]ShapeSegment   `json:"segments,omitempty"`
}

// ShapeSegment is one deterministic ASCII class span or literal.
type ShapeSegment struct {
	Class   *string `json:"class,omitempty"`
	Literal *string `json:"literal,omitempty"`
	LenMin  *uint64 `json:"len_min,omitempty"`
	LenMax  *uint64 `json:"len_max,omitempty"`
}

// ProtocolRef selects a literal BRC-43 tuple or a wallet_protocol capture.
type ProtocolRef struct {
	Literal *ProtocolLiteral `json:"literal,omitempty"`
	Capture *string          `json:"capture,omitempty"`
}

// ProtocolLiteral is [securityLevel, "name"].
type ProtocolLiteral struct {
	SecurityLevel int
	Name          string
}

// StringRef selects a literal string or a capture.
type StringRef struct {
	Str     *string `json:"str,omitempty"`
	Capture *string `json:"capture,omitempty"`
}

// CounterpartyRef is either the JSON string "anyone" or a pubkey capture.
type CounterpartyRef struct {
	Anyone  bool
	Capture string
}

// SignedFieldRange is a half-open field range.
type SignedFieldRange struct {
	Fields []int `json:"fields"`
}

// Admit identifies the current output or a relative output to admit.
type Admit struct {
	Output            string `json:"output"`
	Offset            *int   `json:"offset,omitempty"`
	TargetNotOpReturn *bool  `json:"target_not_op_return,omitempty"`
	TargetSpendable   *bool  `json:"target_spendable,omitempty"`
}

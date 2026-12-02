package declared

// Lookup declares stored captures, indexes, selectors, order, and paging.
type Lookup struct {
	Record          []string      `json:"record"`
	Indexes         []Index       `json:"indexes"`
	Selectors       []Selector    `json:"selectors"`
	Combine         string        `json:"combine"`
	RequireSelector *bool         `json:"require_selector"`
	UnknownFields   string        `json:"unknown_fields,omitempty"`
	IgnoredFields   []QueryMember `json:"ignored_fields,omitempty"`
	ListAll         *ListAll      `json:"list_all,omitempty"`
	Exclusive       [][]string    `json:"exclusive"`
	Order           Order         `json:"order"`
	OrderField      *OrderField   `json:"order_field,omitempty"`
	Paging          *Paging       `json:"paging,omitempty"`
	HideExpired     *HideExpired  `json:"hide_expired,omitempty"`
	Legacy          Legacy        `json:"legacy"`
}

// Index maps a capture into one query index.
type Index struct {
	Name      string `json:"name"`
	Capture   string `json:"capture"`
	Mode      string `json:"mode"`
	Normalize string `json:"normalize,omitempty"`
}

// QueryMember is a typed query member accepted without effect.
type QueryMember struct {
	Field string `json:"field"`
	Type  string `json:"type"`
}

// Selector selects an index, outpoint, or multi-valued index.
type Selector struct {
	Field          string   `json:"field"`
	Type           string   `json:"type"`
	Index          *string  `json:"index,omitempty"`
	Match          string   `json:"match,omitempty"`
	Outpoint       *bool    `json:"outpoint,omitempty"`
	OutpointForms  []string `json:"outpoint_forms,omitempty"`
	Multi          *string  `json:"multi,omitempty"`
	MultiModeField *string  `json:"multi_mode_field,omitempty"`
	FirstGroup     *string  `json:"first_group,omitempty"`
	Presence       string   `json:"presence,omitempty"`
	Trim           string   `json:"trim,omitempty"`
	Normalize      string   `json:"normalize,omitempty"`
}

// ListAll declares a field/value pair that bypasses selectors.
type ListAll struct {
	Field string `json:"field"`
	Value string `json:"value"`
	Mode  string `json:"mode,omitempty"`
}

// Order selects a primary ordering and a byte-exact tie order.
type Order struct {
	Mode  string  `json:"mode"`
	Index *string `json:"index,omitempty"`
	Tie   string  `json:"tie,omitempty"`
}

// OrderField maps query values to one of the supported order modes.
type OrderField struct {
	Field  string            `json:"field"`
	Values map[string]string `json:"values"`
}

// Paging declares offset/limit query fields and bounds.
type Paging struct {
	LimitField  string `json:"limit_field"`
	OffsetField string `json:"offset_field"`
	Default     uint64 `json:"default"`
	Max         uint64 `json:"max"`
	Coerce      string `json:"coerce,omitempty"`
}

// HideExpired suppresses numeric capture values before query time.
type HideExpired struct {
	Capture string `json:"capture"`
	Unit    string `json:"unit"`
}

// Legacy controls compatibility-answer metadata.
type Legacy struct {
	Metadata string        `json:"metadata"`
	Fields   []LegacyField `json:"fields,omitempty"`
}

const (
	LegacyRuntimeOutpoint      = "outpoint"
	LegacyRuntimeAdmissionTime = "admission_time"
)

// LegacyField emits one ordered compatibility metadata member.
type LegacyField struct {
	Name         string        `json:"name"`
	Capture      *string       `json:"capture,omitempty"`
	Literal      *TypedLiteral `json:"literal,omitempty"`
	Runtime      *string       `json:"runtime,omitempty"`
	OmitIfAbsent bool          `json:"omit_if_absent,omitempty"`
}

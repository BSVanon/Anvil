package sidecar

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxEntries = 16

var (
	namePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	upstreamPattern = regexp.MustCompile(`^http://(?:127\.0\.0\.1|\[::1\]):([1-9][0-9]{0,4})$`)
)

func ValidName(name string) bool { return namePattern.MatchString(name) }

type Entry struct {
	Name             string   `json:"name"`
	Upstream         string   `json:"upstream"`
	BasePath         string   `json:"base_path"`
	Methods          []string `json:"methods"`
	Auth             string   `json:"auth"`
	PriceSats        int64    `json:"price_sats"`
	TimeoutSecs      int      `json:"timeout_secs"`
	MaxBodyBytes     int64    `json:"max_body_bytes"`
	MaxResponseBytes int64    `json:"max_response_bytes"`
	MaxConcurrent    int      `json:"max_concurrent"`
	HealthPath       string   `json:"health_path"`
	Advertise        bool     `json:"advertise"`
	Description      string   `json:"description"`
	RequestHeaders   []string `json:"request_headers,omitempty"`
	ResponseHeaders  []string `json:"response_headers,omitempty"`
	Stream           string   `json:"stream,omitempty"`
	WebSocket        bool     `json:"websocket,omitempty"`
	WebSocketOrigins []string `json:"websocket_origins,omitempty"`
	MaxStreamSecs    int      `json:"max_stream_secs,omitempty"`
	StreamIdleSecs   int      `json:"stream_idle_secs,omitempty"`
	MaxStreams       int      `json:"max_streams,omitempty"`

	// Optional limits; 0 keeps the built-in value (entry_knobs.go).
	ControlRate           int `json:"control_rate,omitempty"`
	ControlBurst          int `json:"control_burst,omitempty"`
	DecisionTimeoutMillis int `json:"decision_timeout_ms,omitempty"`
	HealthIntervalSecs    int `json:"health_interval_secs,omitempty"`
	HealthTimeoutSecs     int `json:"health_timeout_secs,omitempty"`
	LookupRequestBytes    int `json:"lookup_request_bytes,omitempty"`
	LookupResponseBytes   int `json:"lookup_response_bytes,omitempty"`
	LookupMaxOutpoints    int `json:"lookup_max_outpoints,omitempty"`
	ClientRatePerMin      int `json:"client_rate_per_min,omitempty"`
	ClientBurst           int `json:"client_burst,omitempty"`

	// Control listener event grants. An omitted grant is empty.
	Events []string `json:"events,omitempty"`

	// Control listener call grants. An omitted grant is empty.
	Scopes []string `json:"scopes,omitempty"`

	// Pricing fields: see validatePricing, below.
	Pricing      string `json:"pricing"`
	MaxPriceSats int64  `json:"max_price_sats"`

	// Optional decision bindings. The registry validates local ownership.
	LookupServices  []string `json:"lookup_services,omitempty"`
	AdmissionTopics []string `json:"admission_topics,omitempty"`
	EnvelopeTopics  []string `json:"envelope_topics,omitempty"`

	revision        string
	instance        string
	edit            string
	credentialBound bool
}

// Revision identifies this version of an entry across registry restarts.
func (e Entry) Revision() string { return e.revision }

// Instance identifies the registration across edits, including price changes.
func (e Entry) Instance() string { return e.instance }

// DefaultEntry supplies the defaults for callers constructing entries in Go.
// Add and Set validate the resulting entry, including explicitly set zeros.
func DefaultEntry(name, upstream string) Entry {
	return Entry{
		Name: name, Upstream: upstream, BasePath: "/",
		Methods: []string{http.MethodGet, http.MethodPost}, Auth: "brc31",
		TimeoutSecs: 15, MaxBodyBytes: 1048576, MaxResponseBytes: 4194304,
		MaxConcurrent: 32, HealthPath: "/health", Advertise: true,
		Pricing: PricingFixed,
	}
}

func (e *Entry) UnmarshalJSON(data []byte) error {
	value := entryJSON(DefaultEntry("", ""))
	if err := decodeEntry(data, &value); err != nil {
		return err
	}
	*e = Entry(value)
	return nil
}

type entryJSON Entry

func decodeEntry(data []byte, value any) error {
	// Reject null fields, which otherwise silently keep scalar defaults.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return &entryRefusal{"invalid sidecar entry"}
	}
	for _, field := range fields {
		if bytes.Equal(field, []byte("null")) {
			return &entryRefusal{"invalid null sidecar field"}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return &entryRefusal{"invalid sidecar field"}
	}
	return nil
}

func (e Entry) validate() error {
	if (e.credentialBound || e.instance != "") && !validHexToken(e.instance, 16) {
		return &entryRefusal{"invalid sidecar instance"}
	}
	if !namePattern.MatchString(e.Name) {
		return &entryRefusal{"invalid sidecar name"}
	}
	upstream := upstreamPattern.FindStringSubmatch(e.Upstream)
	if upstream == nil {
		return &entryRefusal{"invalid sidecar upstream"}
	}
	if port, err := strconv.ParseUint(upstream[1], 10, 16); err != nil || port == 0 {
		return &entryRefusal{"invalid sidecar upstream port"}
	}
	if !validPath(e.BasePath) || !validPath(e.HealthPath) {
		return &entryRefusal{"invalid sidecar path"}
	}
	if e.Methods == nil {
		return &entryRefusal{"invalid sidecar methods"}
	}
	seen := make(map[string]bool)
	for _, method := range e.Methods {
		switch method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return &entryRefusal{"invalid sidecar method"}
		}
		if seen[method] {
			return &entryRefusal{"duplicate sidecar method"}
		}
		seen[method] = true
	}
	if e.Auth != "none" && e.Auth != "brc31" {
		return &entryRefusal{"invalid sidecar auth"}
	}
	for _, bound := range []struct {
		value, min, max int64
		message         string
	}{
		{e.PriceSats, 0, 100000000, "invalid sidecar price"},
		{int64(e.TimeoutSecs), 1, 120, "invalid sidecar timeout"},
		{e.MaxBodyBytes, 1, 8388608, "invalid sidecar request limit"},
		{e.MaxResponseBytes, 1, 33554432, "invalid sidecar response limit"},
		{int64(e.MaxConcurrent), 1, 512, "invalid sidecar concurrency limit"},
	} {
		if bound.value < bound.min || bound.value > bound.max {
			return &entryRefusal{bound.message}
		}
	}
	if !utf8.ValidString(e.Description) || utf8.RuneCountInString(e.Description) > 140 ||
		strings.ContainsFunc(e.Description, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return &entryRefusal{"invalid sidecar description"}
	}
	if err := e.validateKnobs(); err != nil {
		return err
	}
	if err := e.validateEvents(); err != nil {
		return err
	}
	if err := e.validateBindingNames(); err != nil {
		return err
	}
	if err := e.validatePricing(); err != nil {
		return err
	}
	if err := e.validateHeaderLists(false); err != nil {
		return err
	}
	if err := e.validateStream(); err != nil {
		return err
	}
	return e.validateScopes()
}

// validateEvents validates the side-car control event grants.
func (e Entry) validateEvents() error {
	var seen [familyCount]bool
	for _, name := range e.Events {
		family, ok := parseFamily(name)
		if !ok || seen[family] {
			return &entryRefusal{"invalid or duplicate sidecar event family"}
		}
		seen[family] = true
	}
	return nil
}

const (
	ScopePublish       = "publish"
	ScopeOverlaySubmit = "overlay_submit"
	ScopeBroadcast     = "broadcast"
	ScopePrivateRead   = "private_read"
	ScopeAdminRead     = "admin_read"
	ScopeAdminWrite    = "admin_write"
	ScopeWatch         = "watch"
)

func (e Entry) validateScopes() error {
	seen := make(map[string]bool)
	for _, scope := range e.Scopes {
		switch scope {
		case ScopePublish, ScopeOverlaySubmit, ScopeBroadcast, ScopePrivateRead, ScopeAdminRead, ScopeAdminWrite, ScopeWatch:
		default:
			return &entryRefusal{"invalid sidecar scope"}
		}
		if seen[scope] {
			return &entryRefusal{"duplicate sidecar scope"}
		}
		seen[scope] = true
	}
	return nil
}

func validPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.Contains(path, "..") && len(path) <= 128 &&
		utf8.ValidString(path) && safePath(path)
}

func safePath(path string) bool {
	lower := strings.ToLower(path)
	if strings.Contains(path, "\\") || strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") || strings.Contains(path, "%25") {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if unsafeSegment(segment) {
			return false
		}
		decoded, err := url.PathUnescape(segment)
		if err == nil && unsafeSegment(decoded) {
			return false
		}
	}
	return true
}

func unsafeSegment(segment string) bool {
	name, _, hasParams := strings.Cut(segment, ";")
	return name == "." || name == ".." || (hasParams && strings.Trim(segment, ".;") == "") ||
		strings.ContainsFunc(segment, unicode.IsControl)
}

// --- Pricing fields ---

const (
	// PricingFixed charges price_sats for every request; 0 is free.
	PricingFixed = "fixed"
	// PricingSidecar lets the side-car name each request's price: it answers
	// the node's unpaid forward 402 with X-Anvil-Sidecar-Price (price.go).
	PricingSidecar = "sidecar"
	maxPriceSats   = 100000000
)

// validatePricing checks the pricing fields together. pricing=sidecar binds
// each price the side-car names to the node's BRC-105 challenge, and BRC-105
// needs the caller's BRC-31 identity, so it requires auth=brc31. A route
// without one (auth=none) can still charge a fixed price_sats: the gate takes
// BRC-121 and direct X-Bsv-Payment without an identity.
func (e Entry) validatePricing() error {
	switch e.Pricing {
	case PricingFixed:
		if e.MaxPriceSats != 0 {
			return &entryRefusal{"max_price_sats is set only with pricing=sidecar"}
		}
		return nil
	case PricingSidecar:
	default:
		return &entryRefusal{"invalid sidecar pricing: use fixed or sidecar"}
	}
	if e.Auth != "brc31" {
		return &entryRefusal{"pricing=sidecar requires auth=brc31: the node binds the side-car's price to a BRC-105 challenge, which needs the caller's BRC-31 identity"}
	}
	if e.PriceSats != 0 {
		return &entryRefusal{"pricing=sidecar requires price_sats=0: the side-car names each price"}
	}
	if e.MaxPriceSats < 1 || e.MaxPriceSats > maxPriceSats {
		return &entryRefusal{"pricing=sidecar requires max_price_sats from 1 to 100000000"}
	}
	return nil
}

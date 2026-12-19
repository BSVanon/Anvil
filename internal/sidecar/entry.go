package sidecar

import (
	"bytes"
	"encoding/json"
	"errors"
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

	// Control listener event grants. An omitted grant is empty.
	Events []string `json:"events,omitempty"`

	revision uint64
}

// DefaultEntry supplies the defaults for callers constructing entries in Go.
// Add and Set validate the resulting entry, including explicitly set zeros.
func DefaultEntry(name, upstream string) Entry {
	return Entry{
		Name: name, Upstream: upstream, BasePath: "/",
		Methods: []string{http.MethodGet, http.MethodPost}, Auth: "brc31",
		TimeoutSecs: 15, MaxBodyBytes: 1048576, MaxResponseBytes: 4194304,
		MaxConcurrent: 32, HealthPath: "/health", Advertise: true,
	}
}

func (e *Entry) UnmarshalJSON(data []byte) error {
	type plain Entry
	value := plain(DefaultEntry("", ""))
	// Reject null fields, which otherwise silently keep scalar defaults.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return errors.New("invalid sidecar entry")
	}
	for _, field := range fields {
		if bytes.Equal(field, []byte("null")) {
			return errors.New("invalid null sidecar field")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return errors.New("invalid sidecar field")
	}
	*e = Entry(value)
	return nil
}

func (e Entry) validate() error {
	if !namePattern.MatchString(e.Name) {
		return errors.New("invalid sidecar name")
	}
	upstream := upstreamPattern.FindStringSubmatch(e.Upstream)
	if upstream == nil {
		return errors.New("invalid sidecar upstream")
	}
	if port, err := strconv.ParseUint(upstream[1], 10, 16); err != nil || port == 0 {
		return errors.New("invalid sidecar upstream port")
	}
	if !validPath(e.BasePath) || !validPath(e.HealthPath) {
		return errors.New("invalid sidecar path")
	}
	if e.Methods == nil {
		return errors.New("invalid sidecar methods")
	}
	seen := make(map[string]bool)
	for _, method := range e.Methods {
		switch method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return errors.New("invalid sidecar method")
		}
		if seen[method] {
			return errors.New("duplicate sidecar method")
		}
		seen[method] = true
	}
	if e.Auth != "none" && e.Auth != "brc31" {
		return errors.New("invalid sidecar auth")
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
			return errors.New(bound.message)
		}
	}
	if !utf8.ValidString(e.Description) || utf8.RuneCountInString(e.Description) > 140 ||
		strings.ContainsFunc(e.Description, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("invalid sidecar description")
	}
	return e.validateEvents()
}

// validateEvents validates the side-car control event grants.
func (e Entry) validateEvents() error {
	var seen [familyCount]bool
	for _, name := range e.Events {
		family, ok := parseFamily(name)
		if !ok || seen[family] {
			return errors.New("invalid or duplicate sidecar event family")
		}
		seen[family] = true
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

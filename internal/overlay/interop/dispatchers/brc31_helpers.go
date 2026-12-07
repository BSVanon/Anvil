package dispatchers

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// --- helpers ---

func checkStatus(got, want int) string {
	if want == 0 || got == want {
		return ""
	}
	return fmt.Sprintf("status: got %d, want %d", got, want)
}

func checkErrorBody(rawGot []byte, wantBody json.RawMessage) string {
	if len(wantBody) == 0 {
		return ""
	}
	var got, want map[string]any
	if err := json.Unmarshal(rawGot, &got); err != nil {
		return "response body is not JSON: " + err.Error()
	}
	if err := json.Unmarshal(wantBody, &want); err != nil {
		return "expected body is not JSON: " + err.Error()
	}
	for k, v := range want {
		if got[k] != v {
			return fmt.Sprintf("body field %q: got %v, want %v", k, got[k], v)
		}
	}
	return ""
}

// typeSentinels is the closed set of strings checkBodyShape treats as type
// names. Any other value in body_shape is a literal expected value.
//
// This distinction matters because vectors mix type assertions and literal
// assertions in the same body_shape map. For example vector .1 specifies
// `messageType: "initialResponse"` (literal) alongside `identityKey: "string"`
// (type). Literal strings must not be treated as type sentinels.
var typeSentinels = map[string]bool{
	"string":  true,
	"array":   true,
	"object":  true,
	"number":  true,
	"boolean": true,
	"null":    true,
}

// checkBodyShape verifies that every key in shape is present in the response
// body, with the right type (when shape carries a type sentinel) or literal
// value (when shape carries any other value).
func checkBodyShape(rawGot []byte, shape map[string]any) string {
	if len(shape) == 0 {
		return ""
	}
	var got map[string]any
	if err := json.Unmarshal(rawGot, &got); err != nil {
		return "response body is not JSON: " + err.Error()
	}
	for key, sentinel := range shape {
		val, ok := got[key]
		if !ok {
			return fmt.Sprintf("body missing field %q", key)
		}

		// Type sentinel path: sentinel is a string AND in the closed set.
		if sentinelStr, isStr := sentinel.(string); isStr && typeSentinels[sentinelStr] {
			if !valueMatchesType(val, sentinelStr) {
				return fmt.Sprintf("body field %q: type %T does not match shape %q", key, val, sentinelStr)
			}
			continue
		}

		// Literal path: sentinel is an expected value, must equal got.
		if !jsonValuesEqual(sentinel, val) {
			return fmt.Sprintf("body field %q: got %v (%T), want literal %v (%T)", key, val, val, sentinel, sentinel)
		}
	}
	return ""
}

func valueMatchesType(v any, want string) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	default:
		return false // closed set — anything outside it is a literal, not a type
	}
}

// jsonValuesEqual compares two JSON-decoded values for literal equality.
// Numbers from json.Unmarshal-into-any come back as float64; strings and
// bools compare directly. Nested maps/arrays use reflect-like recursion.
func jsonValuesEqual(want, got any) bool {
	switch w := want.(type) {
	case nil:
		return got == nil
	case string:
		g, ok := got.(string)
		return ok && w == g
	case bool:
		g, ok := got.(bool)
		return ok && w == g
	case float64:
		g, ok := got.(float64)
		return ok && w == g
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !jsonValuesEqual(w[i], g[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for k, v := range w {
			if !jsonValuesEqual(v, g[k]) {
				return false
			}
		}
		return true
	default:
		return fmt.Sprintf("%v", want) == fmt.Sprintf("%v", got)
	}
}

// checkResponseHeaders ensures every name in required is present in headers.
// Header.Get returns "" both when missing and when set to "", so we check the
// underlying map.
func checkResponseHeaders(headers http.Header, required []string) string {
	for _, name := range required {
		// http.Header normalizes keys via textproto canonical form on Set;
		// httptest.Recorder may emit raw lowercase. Check both.
		if _, ok := headers[name]; !ok {
			canonical := canonicalHeaderKey(name)
			if _, ok2 := headers[canonical]; !ok2 {
				return fmt.Sprintf("response missing required header %q", name)
			}
		}
	}
	return ""
}

func canonicalHeaderKey(s string) string {
	// Lightweight canonicalization: uppercase first letter of each word
	// (separated by '-'). Matches net/textproto's CanonicalMIMEHeaderKey
	// for our header set without importing textproto.
	out := []byte(s)
	upper := true
	for i, b := range out {
		switch {
		case upper && b >= 'a' && b <= 'z':
			out[i] = b - 32
		case !upper && b >= 'A' && b <= 'Z':
			out[i] = b + 32
		}
		upper = b == '-'
	}
	return string(out)
}

func stringInSlice(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

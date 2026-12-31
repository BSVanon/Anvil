package api

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

type logLeakRequestValue struct {
	surface, name, value string
}

// Audit the application request before transport framing adds its own values.
func auditLogLeakRequest(t *testing.T, r *http.Request, s *testlog.Sentinels) []logLeakRequestValue {
	t.Helper()
	values, err := logLeakRequestValues(r, *s)
	require.NoError(t, err)
	require.NoError(t, checkLogLeakRequestValues(values, *s))
	watchLogLeakOuterResponse(t, r, s)
	return values
}

func validateLogLeakRequest(r *http.Request, s testlog.Sentinels) error {
	values, err := logLeakRequestValues(r, s)
	if err != nil {
		return err
	}
	return checkLogLeakRequestValues(values, s)
}

func checkLogLeakRequestValues(values []logLeakRequestValue, s testlog.Sentinels) error {
	marked := make(map[string]bool)
	for _, v := range values {
		// SDK-generated values can carry an exact marker instead of a
		// synthetic sentinel. Both are tracked by the response and log scans.
		marked[v.surface] = marked[v.surface] || s.HasExact(v.value) || s.ContainsSentinel(v.value)
	}
	var problems []string
	for _, v := range values {
		if s.HasExact(v.value) || (v.surface != "binary body" && s.ContainsSentinel(v.value)) {
			continue
		}
		markerSurface := v.surface
		if v == logLeakAlertTargetValue {
			// The closed request object only accepts configured target names.
			markerSurface = "query"
		}
		if logLeakFixedRequestValues[v] == "" {
			problems = append(problems, fmt.Sprintf("untracked %s %s = %q", v.surface, v.name, v.value))
		} else if !marked[markerSurface] {
			problems = append(problems, fmt.Sprintf("%s has fixed %s = %q without a sentinel", v.surface, v.name, v.value))
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("request value audit: %s", strings.Join(problems, "; "))
	}
	return nil
}

func logLeakRequestValues(r *http.Request, s testlog.Sentinels) ([]logLeakRequestValue, error) {
	var values []logLeakRequestValue
	add := func(surface string, fields map[string][]string) {
		for name, list := range fields {
			for _, value := range list {
				values = append(values, logLeakRequestValue{surface, name, value})
			}
		}
	}
	pattern := logLeakRequestPattern(r)
	parts := strings.Split(r.URL.EscapedPath(), "/")
	for i, segment := range strings.Split(pattern, "/") {
		name, wildcard := strings.CutPrefix(segment, "{")
		if !wildcard || segment == "{$}" || i >= len(parts) {
			continue
		}
		name = strings.TrimSuffix(name, "}")
		segments := parts[i : i+1]
		if strings.HasSuffix(name, "...") {
			segments = parts[i:]
		}
		for _, part := range segments {
			if part == "" && strings.HasSuffix(name, "...") {
				continue
			}
			value, err := url.PathUnescape(part)
			if err != nil {
				return nil, err
			}
			values = append(values, logLeakRequestValue{"path", name, value})
		}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	add("query", query)
	for name, list := range r.Header {
		add("header", map[string][]string{strings.ToLower(name): list})
	}
	if r.Body == nil || r.Body == http.NoBody {
		return values, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	media, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case media == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		add("form", form)
	case media == "multipart/form-data":
		form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(int64(len(body)))
		if err != nil {
			return nil, err
		}
		defer form.RemoveAll()
		add("form", form.Value)
		for name, files := range form.File {
			for _, file := range files {
				values = append(values, logLeakRequestValue{"form", name, file.Filename})
			}
		}
	case len(body) > 0 && media == "application/octet-stream":
		values = append(values, logLeakBinaryRequestValues(body)...)
	case json.Valid(body):
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		logLeakJSONRequestValues(decoder, body, "", s, &values)
	case len(body) > 0:
		values = append(values, logLeakRequestValue{"body", "", string(body)})
	}
	return values, nil
}

func logLeakBinaryRequestValues(body []byte) []logLeakRequestValue {
	lowerHex := hex.EncodeToString(body)
	return []logLeakRequestValue{
		{"binary body", "raw", string(body)},
		{"binary body", "hex", lowerHex},
		{"binary body", "uppercase hex", strings.ToUpper(lowerHex)},
		{"binary body", "base64", base64.StdEncoding.EncodeToString(body)},
		{"binary body", "raw base64", base64.RawStdEncoding.EncodeToString(body)},
		{"binary body", "base64url", base64.URLEncoding.EncodeToString(body)},
		{"binary body", "raw base64url", base64.RawURLEncoding.EncodeToString(body)},
	}
}

func registerLogLeakBinaryRequest(s *testlog.Sentinels, body []byte) {
	for _, value := range logLeakBinaryRequestValues(body) {
		s.RegisterExact("binary request body", value.value)
	}
}

// The decoder walks each occurrence, including duplicate member names.
func logLeakJSONRequestValues(d *json.Decoder, body []byte, field string, s testlog.Sentinels, values *[]logLeakRequestValue) {
	token, _ := d.Token() // Called after validating the document.
	switch token {
	case json.Delim('{'):
		for d.More() {
			key, _ := d.Token()
			name := key.(string)
			if field != "" {
				name = field + "." + name
			}
			logLeakJSONRequestValues(d, body, name, s, values)
		}
		_, _ = d.Token()
	case json.Delim('['):
		start, first := d.InputOffset()-1, len(*values)
		for d.More() {
			logLeakJSONRequestValues(d, body, field+".*", s, values)
		}
		_, _ = d.Token()
		// An explicitly registered byte array is one wire value. Ordinary
		// arrays and any byte array with changed bytes still audit each leaf.
		if wire := string(body[start:d.InputOffset()]); s.HasByteArray(wire) {
			*values = append((*values)[:first], logLeakRequestValue{"body", field, wire})
		}
	default:
		*values = append(*values, logLeakRequestValue{"body", field, fmt.Sprint(token)})
	}
}

// Match the path even when the probe intentionally sends the wrong method.
func logLeakRequestPattern(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	_, pattern := logLeakAuditMux.Handler(r)
	if pattern == "/svc/" && r.URL.Path != pattern {
		return "/svc/{service}/{forwarded...}"
	}
	return pattern
}

var logLeakAuditMux *http.ServeMux

func init() {
	mux := http.NewServeMux()
	registered := make(map[string]bool)
	for row := range logLeakRoutes {
		_, path, qualified := strings.Cut(row, " ")
		if !qualified {
			path = row
		}
		if !registered[path] {
			mux.HandleFunc(path, http.NotFound)
			registered[path] = true
		}
	}
	logLeakAuditMux = mux
}

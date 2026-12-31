package testlog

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

	"github.com/stretchr/testify/require"
)

type RequestValue struct {
	Surface, Name, Value string
}

// AuditRequest checks application values before the HTTP transport adds framing.
func AuditRequest(t *testing.T, r *http.Request, pattern string, s Sentinels, fixed map[RequestValue]string) {
	t.Helper()
	values, err := RequestValues(r, s, pattern)
	require.NoError(t, err)
	require.NoError(t, CheckRequestValues(values, s, fixed, nil))
}

func CheckRequestValues(values []RequestValue, s Sentinels, fixed map[RequestValue]string, markerOverrides map[RequestValue]string) error {
	marked := make(map[string]bool)
	for _, v := range values {
		// SDK-generated values can carry an exact marker instead of a
		// synthetic sentinel. Both are tracked by the response and log scans.
		marked[v.Surface] = marked[v.Surface] || s.HasExact(v.Value) || s.ContainsSentinel(v.Value)
	}
	var problems []string
	for _, v := range values {
		if s.HasExact(v.Value) || (v.Surface != "binary body" && s.ContainsSentinel(v.Value)) {
			continue
		}
		markerSurface := v.Surface
		if override := markerOverrides[v]; override != "" {
			markerSurface = override
		}
		if fixed[v] == "" {
			problems = append(problems, fmt.Sprintf("untracked %s %s = %q", v.Surface, v.Name, v.Value))
		} else if !marked[markerSurface] {
			problems = append(problems, fmt.Sprintf("%s has fixed %s = %q without a sentinel", v.Surface, v.Name, v.Value))
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("request value audit: %s", strings.Join(problems, "; "))
	}
	return nil
}

func RequestValues(r *http.Request, s Sentinels, pattern string) ([]RequestValue, error) {
	var values []RequestValue
	add := func(surface string, fields map[string][]string) {
		for name, list := range fields {
			for _, value := range list {
				values = append(values, RequestValue{surface, name, value})
			}
		}
	}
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
			values = append(values, RequestValue{"path", name, value})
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
				values = append(values, RequestValue{"form", name, file.Filename})
			}
		}
	case len(body) > 0 && media == "application/octet-stream":
		values = append(values, binaryRequestValues(body)...)
	case json.Valid(body):
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		jsonRequestValues(decoder, body, "", s, &values)
	case len(body) > 0:
		values = append(values, RequestValue{"body", "", string(body)})
	}
	return values, nil
}

func binaryRequestValues(body []byte) []RequestValue {
	lowerHex := hex.EncodeToString(body)
	return []RequestValue{
		{"binary body", "raw", string(body)},
		{"binary body", "hex", lowerHex},
		{"binary body", "uppercase hex", strings.ToUpper(lowerHex)},
		{"binary body", "base64", base64.StdEncoding.EncodeToString(body)},
		{"binary body", "raw base64", base64.RawStdEncoding.EncodeToString(body)},
		{"binary body", "base64url", base64.URLEncoding.EncodeToString(body)},
		{"binary body", "raw base64url", base64.RawURLEncoding.EncodeToString(body)},
	}
}

func RegisterBinaryRequest(s *Sentinels, body []byte) {
	for _, value := range binaryRequestValues(body) {
		s.RegisterExact("binary request body", value.Value)
	}
}

// The decoder walks each occurrence, including duplicate member names.
func jsonRequestValues(d *json.Decoder, body []byte, field string, s Sentinels, values *[]RequestValue) {
	token, _ := d.Token() // Called after validating the document.
	switch token {
	case json.Delim('{'):
		for d.More() {
			key, _ := d.Token()
			name := key.(string)
			if field != "" {
				name = field + "." + name
			}
			jsonRequestValues(d, body, name, s, values)
		}
		_, _ = d.Token()
	case json.Delim('['):
		start, first := d.InputOffset()-1, len(*values)
		for d.More() {
			jsonRequestValues(d, body, field+".*", s, values)
		}
		_, _ = d.Token()
		// An explicitly registered byte array is one wire value. Ordinary
		// arrays and any byte array with changed bytes still audit each leaf.
		if wire := string(body[start:d.InputOffset()]); s.HasByteArray(wire) {
			*values = append((*values)[:first], RequestValue{"body", field, wire})
		}
	default:
		*values = append(*values, RequestValue{"body", field, fmt.Sprint(token)})
	}
}

package testlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// ValidateJSON requires a single complete value with unique object members.
func ValidateJSON(body []byte) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := readJSONValue(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("unexpected data after JSON value")
	}
	return nil
}

func readJSONValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON member %q", name)
			}
			seen[name] = true
			if err := readJSONValue(d); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := readJSONValue(d); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}

func RequireResponseJSON(t *testing.T, status int, header http.Header, body []byte) {
	t.Helper()
	if len(body) == 0 && (status < 200 || status == http.StatusNoContent || status == http.StatusNotModified) {
		return
	}
	for _, contentType := range header.Values("Content-Type") {
		mimeType, _, _ := strings.Cut(contentType, ";")
		mediaType := strings.ToLower(strings.TrimSpace(mimeType))
		if mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") {
			if err := ValidateJSON(body); err != nil {
				t.Fatalf("response declares %s but contains invalid JSON: %v", mediaType, err)
			}
			return
		}
	}
}

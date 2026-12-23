package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
)

func (s *Server) directAdvertCaller(r *http.Request) bool {
	if s.admin.trustProxy {
		return false
	}
	for header := range r.Header {
		switch strings.ToLower(header) {
		case "x-forwarded-for", "x-real-ip", "forwarded", "x-forwarded-host":
			return false
		}
	}
	source, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && source.Addr().Unmap().IsLoopback()
}

// Only decode top-level names. The decoder scans other values as JSON without
// interpreting them or copying them into a field.
func advertHasBundleFields(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return false
		}
		if name == "identity_bundle" || name == "passphrase" {
			return true
		}
		if err := dec.Decode(&discardAdvertJSON{}); err != nil {
			return false
		}
	}
	return false
}

type discardAdvertJSON struct{}

func (discardAdvertJSON) UnmarshalJSON([]byte) error { return nil }

// Decode the object fields in order so a duplicate dry_run cannot conceal a
// non-boolean value. Bundle opening is a separate step after authorization.
func advertRevokeFields(body []byte) (_ map[string]json.RawMessage, resultErr error) {
	invalid := errors.New("invalid advertisement revoke fields")
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]json.RawMessage)
	defer func() {
		if resultErr != nil {
			clearAdvertFields(fields)
		}
	}()
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, invalid
		}
		if name == "dry_run" && fields[name] != nil {
			return nil, invalid
		}
		var field json.RawMessage
		if err := dec.Decode(&field); err != nil {
			return nil, invalid
		}
		clear(fields[name])
		fields[name] = field
	}
	if _, err := dec.Token(); err != nil {
		return nil, invalid
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid
	}
	return fields, nil
}

func clearAdvertFields(fields map[string]json.RawMessage) {
	for _, raw := range fields {
		clear(raw)
	}
}

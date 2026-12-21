package sidecar

import (
	"encoding/json"
	"strings"
)

// AdvertisementsFromHeartbeat examines the signed payload in place. Only the
// bounded service field is copied for decoding. The rest of the heartbeat is
// independently decoded by its consumers.
func AdvertisementsFromHeartbeat(payload string) ([]Advertisement, bool) {
	raw, duplicate := heartbeatServiceField(payload)
	if duplicate {
		return nil, true
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw[0] == '[' && raw[len(raw)-1] == ']' && strings.TrimSpace(raw[1:len(raw)-1]) == "" {
		return nil, false
	}
	if len(raw) > maxAdvertisementBytes {
		return nil, true
	}
	return DecodeAdvertisements([]byte(raw)), true
}

func heartbeatServiceField(payload string) (field string, duplicate bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(payload), "{")
	if !ok {
		return "", false
	}
	for {
		rest = strings.TrimSpace(rest)
		if len(rest) == 0 || rest[0] != '"' {
			return field, false
		}
		keyEnd := quotedJSONEnd(rest)
		if keyEnd < 0 {
			return field, false
		}
		key := rest[1 : keyEnd-1]
		// A fully escaped spelling of "services" uses at most 48 bytes.
		if len(key) <= 48 && strings.Contains(key, "\\") {
			var decoded string
			if json.Unmarshal([]byte(rest[:keyEnd]), &decoded) == nil {
				key = decoded
			}
		}
		value, ok := strings.CutPrefix(strings.TrimSpace(rest[keyEnd:]), ":")
		if !ok {
			return field, false
		}
		end := heartbeatFieldEnd(value)
		if strings.EqualFold(key, "services") {
			if field != "" {
				return "", true
			}
			field = value[:end]
		}
		if end == len(value) || value[end] != ',' {
			return field, false
		}
		rest = value[end+1:]
	}
}

// heartbeatFieldEnd stops at a delimiter in the containing object. The
// bounded decoder still validates the selected JSON value before using it.
func heartbeatFieldEnd(value string) int {
	depth := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '"':
			end := quotedJSONEnd(value[i:])
			if end < 0 {
				return len(value)
			}
			i += end - 1
		case '[', '{':
			depth++
		case ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return len(value)
}

func quotedJSONEnd(value string) int {
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

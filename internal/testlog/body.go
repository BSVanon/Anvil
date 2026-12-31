package testlog

import (
	"encoding/json"
	"strings"
)

func (s Sentinels) Find(surface, value string) []Finding {
	if (surface != "body" && !strings.HasSuffix(surface, " body")) || !json.Valid([]byte(value)) {
		return s.findText(surface, value)
	}
	// Token returns decoded strings for both keys and values. Unlike decoding
	// into a map it preserves duplicate keys and every value they carry.
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.UseNumber()
	var found []Finding
	for {
		token, err := decoder.Token()
		if err != nil {
			break // EOF after the value validated above.
		}
		switch decoded := token.(type) {
		case string:
			found = append(found, s.findText(surface, decoded)...)
		case json.Number:
			found = append(found, s.findText(surface, decoded.String())...)
		}
	}
	return found
}

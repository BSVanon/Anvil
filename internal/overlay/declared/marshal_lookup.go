package declared

import "encoding/json"

// MarshalJSON preserves an explicitly empty fields array for metadata=fields.
func (legacy Legacy) MarshalJSON() ([]byte, error) {
	if legacy.Metadata == "fields" {
		return json.Marshal(struct {
			Metadata string        `json:"metadata"`
			Fields   []LegacyField `json:"fields"`
		}{Metadata: legacy.Metadata, Fields: legacy.Fields})
	}
	return json.Marshal(struct {
		Metadata string `json:"metadata"`
	}{Metadata: legacy.Metadata})
}

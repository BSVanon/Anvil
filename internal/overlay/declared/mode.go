package declared

import "encoding/json"

// Mode is the author's BRC-183 terminology. The empty value means the member
// was absent. A present JSON member must state one of the two terms.
type Mode string

func (m *Mode) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil || (value != "strict" && value != "federated") {
		return badDeclarationMode()
	}
	*m = Mode(value)
	return nil
}

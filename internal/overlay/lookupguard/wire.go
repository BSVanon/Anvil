package lookupguard

import (
	"encoding/json"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// MarshalAnswer encodes the BRC-24 lookup answer for /lookup.
func MarshalAnswer(answer *lookup.LookupAnswer) ([]byte, error) {
	if answer.Type == lookup.AnswerTypeOutputList {
		return marshalOutputList(answer.Outputs, answer.Result)
	}
	return json.Marshal(answer)
}

// MarshalOutputList encodes a complete JSON page for /lookup.
func (p *JSONPage) MarshalOutputList() ([]byte, error) {
	return marshalOutputList(p.Outputs, nil)
}

func marshalOutputList[T any](outputs []T, result any) ([]byte, error) {
	// brc100-mcp, BRC-24 § Overlay Network Node Processing Steps, step 4
	// defines outputs as an array. Keep it present even when empty.
	if outputs == nil {
		outputs = []T{}
	}
	return json.Marshal(struct {
		Type    lookup.AnswerType `json:"type"`
		Outputs []T               `json:"outputs"`
		Result  any               `json:"result,omitempty"`
	}{lookup.AnswerTypeOutputList, outputs, result})
}

package spendwatch

import (
	"os"
	"strings"
	"testing"
)

func TestAPIReferenceStatesVerifiedSpentScope(t *testing.T) {
	doc, err := os.ReadFile("../../docs/API_REFERENCE.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(doc)
	for _, required := range []string{
		"fetched and hash-checked the spending transaction",
		"input naming this output",
		"unlocking script",
		"output's script era",
		"other inputs, fees, ancestry, or finality",
		"`confirmed:false`",
		"not a finality guarantee",
		"BRC-67/BRC-62",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("verified spent documentation is missing %q", required)
		}
	}
}

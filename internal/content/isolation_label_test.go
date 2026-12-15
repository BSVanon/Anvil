package content

import (
	"strings"
	"testing"
)

func TestIsolationLabelRoundTrip(t *testing.T) {
	for _, outpoint := range []string{
		strings.Repeat("00", 32) + "_0",
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef_42",
		strings.Repeat("ff", 32) + "_4294967295",
	} {
		label, err := EncodeLabel(outpoint)
		if err != nil {
			t.Fatalf("EncodeLabel(%q): %v", outpoint, err)
		}
		if len(label) > 63 {
			t.Fatalf("label length = %d", len(label))
		}
		decoded, err := DecodeLabel(label)
		if err != nil || decoded != outpoint {
			t.Fatalf("DecodeLabel(%q) = %q, %v; want %q", label, decoded, err, outpoint)
		}
	}
}

func TestIsolationLabelRefusals(t *testing.T) {
	valid, err := EncodeLabel(strings.Repeat("01", 32) + "_7")
	if err != nil {
		t.Fatal(err)
	}
	bad := []string{
		valid[:51] + valid[52:],
		"A" + valid[1:],
		"0" + valid[1:],
		valid[:52] + "_7",
		valid[:53] + "07",
		valid[:53] + "4294967296",
		valid + "-0",
	}
	for _, label := range bad {
		if decoded, err := DecodeLabel(label); err == nil {
			t.Fatalf("DecodeLabel(%q) = %q, want error", label, decoded)
		}
	}
}

func TestEncodeLabelRefusesNonCanonicalOutpoints(t *testing.T) {
	for _, outpoint := range []string{
		strings.Repeat("0", 63) + "_0",
		strings.Repeat("A", 64) + "_0",
		strings.Repeat("g", 64) + "_0",
		strings.Repeat("0", 64) + "_00",
		strings.Repeat("0", 64) + "_4294967296",
	} {
		if label, err := EncodeLabel(outpoint); err == nil {
			t.Fatalf("EncodeLabel(%q) = %q, want error", outpoint, label)
		}
	}
}

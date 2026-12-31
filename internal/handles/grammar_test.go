package handles

import (
	"strings"
	"testing"
)

func TestHandleGrammar(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"deggen", "deggen"},
		{"a", "a"},
		{"a.b-c_d", "a.b-c_d"},
		{strings.Repeat("A", 64), strings.Repeat("a", 64)},
		{"UP.Per-CASE", "up.per-case"},
		{"+tag", ""},
		{"name+tag", ""},
		{"name@host", ""},
		{strings.Repeat("a", 65), ""},
		{".a", ""},
		{"a-", ""},
		{"café", ""},
		{"\u212Aelvin", ""},
		{"", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseHandle(tc.input)
			var wantErr error
			if tc.want == "" {
				wantErr = ErrInvalidHandle
			}
			if string(got) != tc.want || err != wantErr {
				t.Fatalf("ParseHandle = %q, %v, want %q, %v", got, err, tc.want, wantErr)
			}
		})
	}
}

func TestDomainGrammar(t *testing.T) {
	label := strings.Repeat("a", 63)
	prefix := label + "." + label + "." + label + "."
	maxDomain := prefix + strings.Repeat("b", 61)
	for _, tc := range []struct{ input, want string }{
		{"lkup.net", "lkup.net"},
		{"XN--BCHER-KVA.Example", "xn--bcher-kva.example"},
		{"one.42a", "one.42a"},
		{"one.4-2", "one.4-2"},
		{maxDomain, maxDomain},
		{"dotless", ""},
		{"example.net.", ""},
		{"1.2.3.4", ""},
		{"[::1]", ""},
		{"::ffff:192.0.2.1", ""},
		{"1.2.3", ""},
		{"name.123", ""},
		{"127.0x1", ""},
		{"0x7f.0x1", ""},
		{"a.0x", ""},
		{"a.0XfF", ""},
		{"a.0xg", "a.0xg"},
		{"a.x0", "a.x0"},
		{maxDomain + "b", ""},
		{label + "a.net", ""},
		{"-example.net", ""},
		{"example-.net", ""},
		{"example..net", ""},
		{"\u212A.net", ""},
		{"bücher.net", ""},
		{"", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseDomain(tc.input)
			var wantErr error
			if tc.want == "" {
				wantErr = ErrInvalidDomain
			}
			if string(got) != tc.want || err != wantErr {
				t.Fatalf("ParseDomain = %q, %v, want %q, %v", got, err, tc.want, wantErr)
			}
		})
	}
}

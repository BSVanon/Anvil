package relay

import "testing"

func TestValidateHeadersAdmitsOnlyThePassThroughSet(t *testing.T) {
	ok, err := ValidateHeaders(map[string]string{
		"x-anvil-capability": "secret", "X-Bsv-Payment": `{"a":  1}`, "x-bsv-channel-update": "u",
		"authorization": "privatetoken abc",
	})
	if err != nil || len(ok) != 4 || ok.Get("X-Bsv-Payment") != `{"a":  1}` {
		t.Fatalf("headers = %v, err %v", ok, err)
	}
	for name, in := range map[string]map[string]string{
		"cookie":         {"Cookie": "a=b"},
		"BRC-31":         {"X-Bsv-Auth-Signature": "sig"},
		"payment answer": {"X-Bsv-Payment-Version": "1.0"},
		"relay header":   {"X-Anvil-Relay-To": "https://node.example/q/" + testID},
		"bearer":         {"Authorization": "Bearer operator-token"},
		"empty name":     {"": "x"},
		"newline value":  {"X-Bsv-Payment": "a\r\nCookie: b"},
		"space in name":  {"X-Bsv-Payment ": "a"},
		"one bad of two": {"X-Bsv-Payment": "ok", "Host": "evil.example"},
	} {
		if got, err := ValidateHeaders(in); err != ErrHeaderRefused || got != nil {
			t.Errorf("%s: headers = %v, err %v", name, got, err)
		}
	}
}

func TestValidateHeadersRefusesNamesThatDifferOnlyInCase(t *testing.T) {
	got, err := ValidateHeaders(map[string]string{"X-Bsv-Payment": "A", "x-bsv-payment": "B"})
	if err != ErrBadRequest || got != nil {
		t.Fatalf("headers = %v, err %v", got, err)
	}
}

func TestValidateContentType(t *testing.T) {
	for _, ok := range []string{"", "text/plain", "application/json; charset=utf-8", "application/octet-stream"} {
		if err := ValidateContentType(ok); err != nil {
			t.Errorf("refused %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"text/plain\r\nX-Injected: 1", "text/plain\n", "text/\x00plain", "text/plain\x7f", "text/plain; =x"} {
		if err := ValidateContentType(bad); err != ErrBadRequest {
			t.Errorf("accepted %q: %v", bad, err)
		}
	}
}

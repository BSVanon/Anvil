package handles

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestResolveSettingsValidation(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name              string
		age, ttl, timeout time.Duration
		invalid           bool
	}{
		{"age minimum", s, 60 * s, s, false},
		{"age below minimum", s - 1, 60 * s, s, true},
		{"age maximum with TTL off", 300 * s, 0, s, false},
		{"age above maximum", 300*s + 1, 0, s, true},
		{"TTL below minimum", s, -1, s, true},
		{"TTL maximum", s, 86400 * s, s, false},
		{"TTL above maximum", s, 86400*s + 1, s, true},
		{"age equals TTL", 60 * s, 60 * s, s, false},
		{"age exceeds TTL", 120 * s, 60 * s, s, true},
		{"timeout below minimum", s, 0, s - 1, true},
		{"timeout maximum", s, 0, 8 * s, false},
		{"timeout above maximum", s, 0, 8*s + 1, true},
		{"no defaults", 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (Settings{RevocationMaxAge: tc.age, TTL: tc.ttl, CheckTimeout: tc.timeout}).Validate()
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestResolveRequestValidation(t *testing.T) {
	const s = time.Second
	handle, err := ParseHandle("Alice")
	require.NoError(t, err)
	domain, err := ParseDomain("Example.COM")
	require.NoError(t, err)
	for _, tc := range []struct {
		name                 string
		change               func(*Request)
		ttl, defaultAge, age time.Duration // zero expected age means invalid
	}{
		{"settings age", nil, 0, 120 * s, 120 * s},
		{"TTL off and max age", func(r *Request) { r.MaxRevocationAge = 300 * s }, 0, s, 300 * s},
		{"TTL exceeded", func(r *Request) { r.MaxRevocationAge = 120 * s }, 60 * s, s, 0},
		{"age equals TTL", func(r *Request) { r.MaxRevocationAge = 60 * s }, 60 * s, s, 60 * s},
		{"minimum age", func(r *Request) { r.MaxRevocationAge = s }, 0, 60 * s, s},
		{"below minimum age", func(r *Request) { r.MaxRevocationAge = s - 1 }, 0, s, 0},
		{"above maximum age", func(r *Request) { r.MaxRevocationAge = 300*s + 1 }, 0, s, 0},
		{"fractional age", func(r *Request) { r.MaxRevocationAge = s + 1 }, 0, s, s + 1},
		{"value caps settings age", func(r *Request) { r.Purpose = PurposeValue }, 0, 120 * s, 60 * s},
		{"value caps explicit age", func(r *Request) { r.Purpose, r.MaxRevocationAge = PurposeValue, 120*s }, 120 * s, s, 60 * s},
		{"value cap follows validation", func(r *Request) { r.Purpose, r.MaxRevocationAge = PurposeValue, 120*s }, 60 * s, s, 0},
		{"value preserves stricter age", func(r *Request) { r.Purpose = PurposeValue }, 0, s, s},
		{"zero handle", func(r *Request) { r.Handle = "" }, 0, s, 0},
		{"malformed handle", func(r *Request) { r.Handle = "alice@" }, 0, s, 0},
		{"noncanonical handle", func(r *Request) { r.Handle = "Alice" }, 0, s, 0},
		{"zero domain", func(r *Request) { r.Domain = "" }, 0, s, 0},
		{"malformed domain", func(r *Request) { r.Domain = "localhost" }, 0, s, 0},
		{"noncanonical domain", func(r *Request) { r.Domain = "example.COM" }, 0, s, 0},
		{"empty certifier", func(r *Request) { r.Certifier = "" }, 0, s, 0},
		{"mixed-case certifier", func(r *Request) { r.Certifier = strings.Replace(r.Certifier, "f", "F", 1) }, 0, s, 0},
		{"malformed certifier", func(r *Request) { r.Certifier = "04" + r.Certifier[2:] }, 0, s, 0},
		{"zero purpose", func(r *Request) { r.Purpose = 0 }, 0, s, 0},
		{"unknown purpose", func(r *Request) { r.Purpose = 255 }, 0, s, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Handle: handle, Domain: domain, Certifier: exampleCertifierHex, Purpose: PurposeDisplay}
			if tc.change != nil {
				tc.change(&req)
			}
			age, err := req.Validate(Settings{RevocationMaxAge: tc.defaultAge, TTL: tc.ttl, CheckTimeout: s})
			require.Equal(t, tc.age, age)
			if tc.age == 0 {
				require.Equal(t, ErrInvalidRequest, err)
				require.EqualError(t, err, "handles: invalid resolve request")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

package config

import (
	"strings"
	"testing"
	"time"
)

func TestBRC31CertificateWaitConfig(t *testing.T) {
	defaults, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := defaults.API.BRC31CertificateWaitDuration(); got != 10*time.Second {
		t.Fatalf("default duration = %v, want 10s", got)
	}

	for _, test := range []struct {
		name  string
		value string
		want  time.Duration
		ok    bool
	}{
		{name: "minimum", value: "1s", want: time.Second, ok: true},
		{name: "ordinary", value: "12.5s", want: 12500 * time.Millisecond, ok: true},
		{name: "maximum", value: "30s", want: 30 * time.Second, ok: true},
		{name: "below minimum", value: "999ms"},
		{name: "above maximum", value: "30.001s"},
		{name: "invalid", value: "soon"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte("[api]\nbrc31_certificate_wait = \"" + test.value + "\"\n"))
			if !test.ok {
				if err == nil || !strings.Contains(err.Error(), "api.brc31_certificate_wait") {
					t.Fatalf("error = %v, want bounded-setting error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.API.BRC31CertificateWaitDuration(); got != test.want {
				t.Fatalf("duration = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBRC31SessionBoundsConfig(t *testing.T) {
	defaults, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := defaults.API.BRC31PendingSessionTTLDuration(); got != 5*time.Minute {
		t.Fatalf("default pending-session TTL = %v, want 5m", got)
	}
	if got := defaults.API.BRC31MaxSessionsLimit(); got != 100_000 {
		t.Fatalf("default max sessions = %d, want 100000", got)
	}

	for _, test := range []struct {
		name  string
		toml  string
		valid bool
	}{
		{name: "minimums", toml: "brc31_pending_session_ttl = \"1m\"\nbrc31_max_sessions = 1000", valid: true},
		{name: "maximums", toml: "brc31_pending_session_ttl = \"1h\"\nbrc31_max_sessions = 1000000", valid: true},
		{name: "ttl below minimum", toml: "brc31_pending_session_ttl = \"59.999s\"\nbrc31_max_sessions = 1000"},
		{name: "ttl above maximum", toml: "brc31_pending_session_ttl = \"1h1ms\"\nbrc31_max_sessions = 1000"},
		{name: "session cap below minimum", toml: "brc31_pending_session_ttl = \"1m\"\nbrc31_max_sessions = 999"},
		{name: "session cap above maximum", toml: "brc31_pending_session_ttl = \"1m\"\nbrc31_max_sessions = 1000001"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte("[api]\n" + test.toml + "\n"))
			if !test.valid {
				if err == nil || !strings.Contains(err.Error(), "api.brc31_") {
					t.Fatalf("error = %v, want bounded BRC-31 setting error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.API.BRC31PendingSessionTTLDuration() < time.Minute || cfg.API.BRC31MaxSessionsLimit() < 1_000 {
				t.Fatalf("accepted values were not retained: %#v", cfg.API)
			}
		})
	}
}

func TestBRC31SessionsPerSourceConfig(t *testing.T) {
	for _, test := range []struct {
		name  string
		toml  string
		want  int
		valid bool
	}{
		{name: "default", toml: "", want: 10_000, valid: true},
		{name: "unset is a tenth of a smaller global cap", toml: "brc31_max_sessions = 1000", want: 100, valid: true},
		{name: "unset is a tenth of a larger global cap", toml: "brc31_max_sessions = 1000000", want: 100_000, valid: true},
		{name: "minimum", toml: "brc31_max_sessions = 1000\nbrc31_max_sessions_per_source = 100", want: 100, valid: true},
		{name: "equal to the global cap", toml: "brc31_max_sessions = 1000000\nbrc31_max_sessions_per_source = 1000000", want: 1_000_000, valid: true},
		{name: "below minimum", toml: "brc31_max_sessions = 1000\nbrc31_max_sessions_per_source = 99"},
		{name: "above the global cap", toml: "brc31_max_sessions = 1000\nbrc31_max_sessions_per_source = 1001"},
		{name: "above the default global cap", toml: "brc31_max_sessions_per_source = 100001"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte("[api]\n" + test.toml + "\n"))
			if !test.valid {
				if err == nil || !strings.Contains(err.Error(), "api.brc31_max_sessions_per_source") {
					t.Fatalf("error = %v, want api.brc31_max_sessions_per_source error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.API.BRC31MaxSessionsPerSourceLimit(); got != test.want {
				t.Fatalf("per-source cap = %d, want %d", got, test.want)
			}
		})
	}
}

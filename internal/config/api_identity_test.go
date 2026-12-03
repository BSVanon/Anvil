package config

import (
	"strings"
	"testing"
)

func TestBRC31SessionsPerIdentityConfig(t *testing.T) {
	for _, test := range []struct {
		name  string
		toml  string
		want  int
		valid bool
	}{
		{name: "default", toml: "", want: 1_000, valid: true},
		{name: "unset follows a smaller global cap", toml: "brc31_max_sessions = 1000", want: 1_000, valid: true},
		{name: "minimum", toml: "brc31_max_sessions_per_identity = 10", want: 10, valid: true},
		{name: "equal to the global cap", toml: "brc31_max_sessions = 1000\nbrc31_max_sessions_per_identity = 1000", want: 1_000, valid: true},
		{name: "negative is refused", toml: "brc31_max_sessions_per_identity = -1"},
		{name: "below minimum", toml: "brc31_max_sessions_per_identity = 9"},
		{name: "above the global cap", toml: "brc31_max_sessions = 1000\nbrc31_max_sessions_per_identity = 1001"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte("[api]\n" + test.toml + "\n"))
			if !test.valid {
				if err == nil || !strings.Contains(err.Error(), "api.brc31_max_sessions_per_identity") {
					t.Fatalf("error = %v, want api.brc31_max_sessions_per_identity error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.API.BRC31MaxSessionsPerIdentityLimit(); got != test.want {
				t.Fatalf("per-identity cap = %d, want %d", got, test.want)
			}
		})
	}
}

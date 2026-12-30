package errclass

import (
	"errors"
	"fmt"
	"testing"
)

var (
	fixedRepair = Fixed("repair the network marker")
	fixedOther  = Fixed("check the configured network")
	fixedEmpty  = Fixed("")
	fixedTwin   = Fixed("repair the network marker")
)

func TestFixedReason(t *testing.T) {
	const private = "private path or value"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"raw", errors.New(private), ""},
		{"wrapped raw", fmt.Errorf("outer: %w", errors.New(private)), ""},
		{"fixed", fixedRepair, fixedRepair.Error()},
		{"wrapped fixed", fmt.Errorf("outer %s: %w", private, fixedRepair), fixedRepair.Error()},
		{"joined fixed", errors.Join(errors.New(private), fmt.Errorf("nested: %w", errors.Join(fixedRepair, fixedOther))), fixedRepair.Error()},
		{"join order", errors.Join(fixedOther, fixedRepair), fixedOther.Error()},
		{"empty fixed first", errors.Join(fixedEmpty, fixedRepair), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Reason(tc.err); got != tc.want {
				t.Errorf("Reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFixedIdentity(t *testing.T) {
	wrapped := fmt.Errorf("wrapped: %w", fixedRepair)
	if !errors.Is(wrapped, fixedRepair) || errors.Is(wrapped, fixedTwin) {
		t.Fatal("fixed sentinel must match only by identity")
	}
}

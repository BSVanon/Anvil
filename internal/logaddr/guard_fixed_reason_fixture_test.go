package logaddr

import (
	"slices"
	"testing"
)

func TestGuardFixedReasons(t *testing.T) {
	const src = `package p
import (
	"fmt"
	fixed "fixture/internal/errclass"
)
const prefix = "fixed "
var clean = fixed.Fixed(prefix + "reason")
var value = "private"
var formatted = fixed.Fixed(fmt.Sprintf("%s", value))
var variable = fixed.Fixed(value)
var nested = fmt.Errorf("wrap: %w", fixed.Fixed("nested"))
var alias = fixed.Fixed
func local() error { return fixed.Fixed("local") }
`
	report := scanFixtureReport(t, map[string]string{
		"p/reason.go":                src,
		"internal/errclass/fixed.go": "package errclass\nfunc Fixed(string) error { return nil }",
	})
	var lines []int
	for _, f := range report.findings {
		if f.pos.Line == 7 {
			t.Errorf("constant package-level initializer was rejected: %s", f)
		}
		lines = append(lines, f.pos.Line)
	}
	slices.Sort(lines)
	if want := []int{9, 10, 11, 12, 13}; !slices.Equal(lines, want) {
		t.Fatalf("fixed reason findings on lines %v, want %v", lines, want)
	}
}

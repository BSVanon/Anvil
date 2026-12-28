package testlog

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRatchetOccurrences(t *testing.T) {
	finding := Finding{"log", "txid"}
	known := Known{Finding: finding, Detail: "fixture", Owner: "owner"}
	if scenario := os.Getenv("TESTLOG_RATCHET_SCENARIO"); scenario != "" {
		switch scenario {
		case "extra":
			Check(t, []Finding{finding, finding}, known)
		case "exact":
			Check(t, []Finding{finding, finding}, known, known)
		case "missing":
			Check(t, []Finding{finding}, known, known)
		}
		return
	}
	for _, row := range []struct {
		scenario, strict string
		new, stale, hits int
	}{
		{"extra", "0", 1, 0, 0},
		{"extra", "1", 1, 0, 1},
		{"exact", "0", 0, 0, 0},
		{"exact", "1", 0, 0, 2},
		{"missing", "0", 0, 1, 0},
		{"missing", "1", 0, 1, 1},
	} {
		t.Run(row.scenario+"/strict="+row.strict, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRatchetOccurrences$")
			cmd.Env = append(os.Environ(), "TESTLOG_RATCHET_SCENARIO="+row.scenario, "ANVIL_LOGLEAK_STRICT="+row.strict)
			output, err := cmd.CombinedOutput()
			got := string(output)
			if strings.Count(got, "new finding") != row.new || strings.Count(got, "stale baseline") != row.stale ||
				strings.Count(got, "owner owns fixture") != row.hits || (err != nil) != (row.new+row.stale+row.hits > 0) {
				t.Fatalf("unexpected ratchet result (%v):\n%s", err, output)
			}
		})
	}
}

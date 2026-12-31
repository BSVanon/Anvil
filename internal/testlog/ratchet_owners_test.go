package testlog

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestLogLeakSupplementalKnownOwners(t *testing.T) {
	RequireKnownOwners(t, nil)
}

func TestRatchetRejectsDisallowedOwners(t *testing.T) {
	finding := Finding{"log", "txid"}
	known := Known{Finding: finding, Detail: "fixture", Owner: "G2b"}
	switch os.Getenv("TESTLOG_BAD_OWNER_SOURCE") {
	case "registration":
		AddKnownOccurrences(t.Name(), known)
		return
	case "supplemental":
		AddKnownOccurrences(t.Name(), known)
		Check(t, []Finding{finding})
		return
	case "inline":
		Check(t, []Finding{finding}, known)
		return
	}
	for _, source := range []string{"registration", "supplemental", "inline"} {
		t.Run(source, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRatchetRejectsDisallowedOwners$")
			cmd.Env = append(os.Environ(), "TESTLOG_BAD_OWNER_SOURCE="+source, "ANVIL_LOGLEAK_STRICT=0")
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), `known hit owner "G2b" is outside the accepted v3.12.0 owner set {1.1}`) {
				t.Fatalf("invalid owner accepted or wrong failure (%v):\n%s", err, output)
			}
		})
	}
}

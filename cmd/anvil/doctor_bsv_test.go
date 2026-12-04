package main

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/netguard"
)

func TestDoctorAllModeCountsBSVNameChecksAsSkipped(t *testing.T) {
	netguard.ResetForTest(t)
	if err := netguard.Configure("socks5h://127.0.0.1:1", "all"); err != nil {
		t.Fatal(err)
	}
	result := doctorBSVNodeResult{issues: -1}
	out := captureStdout(t, func() {
		result = doctorBSVNodeChecks([]string{"one.example:8333", "two.example:8333"})
	})
	if result.issues != 0 || result.skipped != 2 || result.checked != 0 || result.reachable != 0 || strings.Count(out, "(skipped)") != 2 || strings.Contains(out, "reachable") {
		t.Fatalf("result=%+v output=%q, want two skipped and no checked or reachable nodes", result, out)
	}
}

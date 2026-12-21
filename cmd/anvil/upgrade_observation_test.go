package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestRootObservationRecordsPreciseResults(t *testing.T) {
	for _, test := range []struct{ run, outcome, result string }{
		{"waiting_delay", "waiting_delay", "waiting_delay"},
		{"waiting", "waiting_delay", "waiting"},
		{"backing_off", "waiting_delay", "backing_off"},
		{"held_major", "waiting_delay", "held_major"},
		{"skipped", "waiting_delay", "skipped"},
		{"failed", "install_failed", "failed"},
		{"needs_attention", "install_failed", "needs_attention"},
		{"installed", "upgraded", "installed"},
		{"up_to_date", "up_to_date", "up_to_date"},
		{"disabled", "disabled", "off"},
		{"installed_with_warnings", "upgraded", "installed"},
		{"lock_busy", "lock_busy", "skipped"},
		{"desired_missing", "desired_missing", "needs_attention"},
	} {
		t.Run(test.run, func(t *testing.T) {
			deps, _, now := automaticTestDeps(t)
			run := autoRunResult{Result: test.run, Message: "private diagnostic at /root/run.log"}
			want := updatepolicy.Observed{
				CheckedAt: now.Unix(), PerService: map[string]string{}, Outcome: test.outcome,
				RunningVersion: deps.current, Result: test.result, Message: updatepolicy.ObservedMessage(test.result),
			}
			if test.run == "waiting" {
				run.EligibleAt = now
				want.EligibleAt = formatAutoTime(*now)
			}
			if err := writeAutomaticObservation(deps, autoPolicyCandidate{}, want.PerService, test.outcome, run); err != nil {
				t.Fatal(err)
			}
			got, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
			if err != nil || reason != "" || !reflect.DeepEqual(got, want) || got.Message == "" || strings.Contains(got.Message, "/") {
				t.Fatalf("observed=%+v reason=%q err=%v want=%+v", got, reason, err, want)
			}
		})
	}
}

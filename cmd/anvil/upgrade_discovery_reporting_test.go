package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

func TestChainDiscoveryCandidateBoundReportsThroughCLIAndTimer(t *testing.T) {
	report := releasechain.DiscoveryResult{
		Source: "chain", Status: releasechain.DiscoveryStatusNotFound, Incomplete: true, IncompleteBound: releasechain.DiscoveryCandidateBound,
		SkipCounts: map[string]int{releasechain.SkipCandidateBound: 1},
	}
	output := captureStdout(t, func() { printChainDiscovery(report) })
	if !strings.Contains(output, "incomplete=true") || !strings.Contains(output, "incomplete_bound=candidate_bound") {
		t.Fatalf("CLI output=%q", output)
	}

	deps, _, _ := automaticTestDeps(t)
	deps.resolve = func() (autoLatestRelease, error) {
		return autoLatestRelease{Source: "chain", Discovery: report}, errors.New("chain discovery found no valid signed release")
	}
	result := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if result.Result != "failed" || !result.DiscoveryIncomplete || result.DiscoveryBound != releasechain.DiscoveryCandidateBound || !strings.Contains(result.Message, "incomplete") || !strings.Contains(result.Message, "candidate_bound") {
		t.Fatalf("timer result=%+v", result)
	}
	raw, err := os.ReadFile(deps.paths.statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		LastRun map[string]any `json:"last_run"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.LastRun["discovery_incomplete"] != true || state.LastRun["discovery_bound"] != "candidate_bound" {
		t.Fatalf("timer state=%v", state.LastRun)
	}

	reasons := map[string]string{"node-a": updatepolicy.ReasonValid}
	if err := writeAutomaticObservation(deps, autoPolicyCandidate{}, reasons, observedOutcome(result), result); err != nil {
		t.Fatal(err)
	}
	observed, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if err != nil || reason != "" || !observed.DiscoveryIncomplete || observed.DiscoveryBound != "candidate_bound" {
		t.Fatalf("observed=%+v reason=%q err=%v", observed, reason, err)
	}
	statusOutput := captureStdout(t, func() {
		printAutomaticUpdateStatus(updatepolicy.Status{Observed: &observed}, false)
	})
	if !strings.Contains(statusOutput, "Discovery scan: incomplete (candidate_bound)") {
		t.Fatalf("status output=%q", statusOutput)
	}
	summary := autoRunSummary(autoRunResult{Result: "failed", Message: "write observed state", DiscoveryIncomplete: true, DiscoveryBound: "candidate_bound"})
	if !strings.Contains(summary, "discovery scan incomplete at candidate_bound") {
		t.Fatalf("summary=%q", summary)
	}
}

func TestIncompleteSelectedReportSurvivesConfirmationTimeFailure(t *testing.T) {
	report := releasechain.DiscoveryResult{
		Source: "chain", Status: releasechain.DiscoveryStatusSelected,
		Version: "v3.7.1", ManifestTxid: strings.Repeat("a", 64),
		Incomplete: true, IncompleteBound: releasechain.DiscoveryCandidateBound,
	}
	release := autoLatestRelease{
		Target: releaseTarget{tag: report.Version, manifestTxid: report.ManifestTxid},
		Source: "chain", Discovery: report,
	}
	deps, _, _ := automaticTestDeps(t)
	deps.resolve = func() (autoLatestRelease, error) {
		return resolveAutomaticChainTime(context.Background(), nil, release)
	}

	result := runAutomaticUpdate(defaultAutoUpdateDelay, deps)
	if result.Result != "failed" || result.Release != report.Version || !result.DiscoveryIncomplete || result.DiscoveryBound != releasechain.DiscoveryCandidateBound {
		t.Fatalf("timer result=%+v", result)
	}
	raw, err := os.ReadFile(deps.paths.statePath)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		LastRun map[string]any `json:"last_run"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.LastRun["release"] != report.Version || state.LastRun["discovery_incomplete"] != true || state.LastRun["discovery_bound"] != releasechain.DiscoveryCandidateBound {
		t.Fatalf("timer state=%v", state.LastRun)
	}

	reasons := map[string]string{"node-a": updatepolicy.ReasonValid}
	if err := writeAutomaticObservation(deps, autoPolicyCandidate{}, reasons, observedOutcome(result), result); err != nil {
		t.Fatal(err)
	}
	observed, reason, err := deps.scope.ReadObserved(deps.paths.observedPath)
	if err != nil || reason != "" {
		t.Fatalf("observed=%+v reason=%q err=%v", observed, reason, err)
	}
	statusOutput := captureStdout(t, func() {
		printAutomaticUpdateStatus(updatepolicy.Status{Observed: &observed}, false)
	})
	if !strings.Contains(statusOutput, "Discovery scan: incomplete (candidate_bound)") {
		t.Fatalf("status output=%q", statusOutput)
	}
}

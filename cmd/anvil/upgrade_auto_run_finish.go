package main

import "time"

func failAutoRun(state *autoUpdateState, release, message string, deps autoUpdateDeps) autoRunResult {
	eventAt := deps.now().UTC()
	count := 1
	if state.Failure != nil && state.Failure.Release == release {
		count = state.Failure.Count + 1
	}
	hours := 24
	if count <= 5 {
		hours = 1 << (count - 1)
	}
	if hours > 24 {
		hours = 24
	}
	state.Failure = &autoFailureState{Release: release, Count: count, NextTryAt: formatAutoTime(eventAt.Add(time.Duration(hours) * time.Hour))}
	return finishAutoRun(state, autoRunResult{Result: "failed", Release: release, Message: message}, eventAt, deps, false)
}

func finishAutoRun(state *autoUpdateState, result autoRunResult, eventAt time.Time, deps autoUpdateDeps, installationStarted bool) autoRunResult {
	if result.DiscoveryConfigStatus == "" {
		result.DiscoveryConfigStatus = deps.discoveryStatus
	}
	if !result.DiscoveryIncomplete {
		result.DiscoveryIncomplete = deps.discoveryPartial
		result.DiscoveryBound = deps.discoveryBound
	}
	if result.DiscoveryIncomplete {
		bound := result.DiscoveryBound
		if bound == "" {
			bound = "unknown_bound"
		}
		result.DiscoveryBound = bound
		result.Message += "; chain discovery scan incomplete at " + bound
	}
	var eligible *string
	if result.EligibleAt != nil {
		formatted := formatAutoTime(*result.EligibleAt)
		eligible = &formatted
	}
	state.LastRun = &autoLastRun{At: formatAutoTime(eventAt), Result: result.Result, Release: result.Release, EligibleAt: eligible, Message: storedAutoResultCode(result.Result), DiscoveryConfigStatus: result.DiscoveryConfigStatus, DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound}
	if err := writeAutoState(deps, *state); err != nil {
		message := result.Message + "; " + upgradeDiagnostic("persist automatic-update outcome", err)
		if installationStarted {
			return autoRunResult{Result: "needs_attention", Release: result.Release, Message: message, DiscoveryConfigStatus: result.DiscoveryConfigStatus, DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound}
		}
		return autoRunResult{Result: "failed", Release: result.Release, Message: message, DiscoveryConfigStatus: result.DiscoveryConfigStatus, DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound}
	}
	return result
}

func writeAutoState(deps autoUpdateDeps, state autoUpdateState) error {
	writer := deps.writeState
	if writer == nil {
		writer = writeAutoUpdateState
	}
	return writer(deps.paths.statePath, state, deps.scope)
}

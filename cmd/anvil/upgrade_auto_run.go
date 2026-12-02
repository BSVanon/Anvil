package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

const (
	defaultAutoUpdateDelay = 24 * time.Hour
	maxAutoUpdateDelay     = 720 * time.Hour
)

type autoUpdatePaths struct {
	systemdDir   string
	statePath    string
	lockPath     string
	observedPath string
	nodeDataDir  string
}

var productionAutoUpdatePaths = autoUpdatePaths{
	systemdDir:   "/etc/systemd/system",
	statePath:    "/var/lib/anvil_upgrade/state.json",
	lockPath:     "/run/anvil_upgrade.lock",
	observedPath: "/run/anvil_upgrade/observed.json",
}

type autoLatestRelease struct {
	Target                releaseTarget
	Source                string
	Discovery             releasechain.DiscoveryResult
	DiscoveryConfigStatus string
	PublishedAt           string
	Prerelease            bool
	Draft                 bool
	ServerDate            time.Time
}

type autoUpdateDeps struct {
	paths            autoUpdatePaths
	scope            updatepolicy.RootScope
	now              func() time.Time
	current          string
	resolve          func() (autoLatestRelease, error)
	resolveConfig    func(autoServiceTarget) (autoLatestRelease, error)
	inspect          func(releaseTarget) error
	preflight        func() error
	upgrade          func(releaseTarget, bool, func() error, func(string)) (upgradeApplyResult, error)
	lock             func(string) (func(), bool, error)
	systemctl        func(...string) (string, error)
	unitInfo         func(string) (effectiveUnit, error)
	hasKeys          func() error
	owner            func(string) error
	writeState       func(string, autoUpdateState, updatepolicy.RootScope) error
	mutationBoundary func(string)
	discoveryStatus  string
	discoveryPartial bool
	discoveryBound   string
}

type autoRunResult struct {
	Result                string
	Release               string
	EligibleAt            *time.Time
	Message               string
	DiscoveryConfigStatus string
	DiscoveryIncomplete   bool
	DiscoveryBound        string
}

func productionAutoUpdateDeps() autoUpdateDeps {
	artifactDeps := productionUpgradeArtifactDeps()
	return autoUpdateDeps{
		paths:   productionAutoUpdatePaths,
		scope:   updatepolicy.SystemRootScope,
		now:     time.Now,
		current: anvilversion.Version,
		resolve: func() (autoLatestRelease, error) {
			return resolveLatestAutoReleaseFromConfig(autoServiceTarget{}, anvilversion.Version, updatepolicy.SystemRootScope)
		},
		resolveConfig: func(target autoServiceTarget) (autoLatestRelease, error) {
			return resolveLatestAutoReleaseFromConfig(target, anvilversion.Version, updatepolicy.SystemRootScope)
		},
		inspect: func(target releaseTarget) error {
			if target.manifestTxid != "" {
				ctx, cancel := context.WithTimeout(context.Background(), metadataRequestLimit)
				defer cancel()
				_, _, err := fetchVerifiedManifest(ctx, target.manifestTxid, target.chainVerifyDeps)
				return err
			}
			_, err := inspectReleaseSignature(target, artifactDeps)
			return err
		},
		preflight: func() error {
			return automaticUpgradePreflight("/etc/systemd/system", strictRunningAnvilServices)
		},
		upgrade: func(target releaseTarget, allowUnsigned bool, beforeApply func() error, boundary func(string)) (upgradeApplyResult, error) {
			if target.manifestTxid != "" {
				return installAutomaticChainRelease(target, beforeApply, boundary)
			}
			step("Downloading and verifying release")
			var applied upgradeApplyResult
			_, err := verifyReleaseThen(target, "", allowUnsigned, artifactDeps, func(verified verifiedRelease) error {
				ok(fmt.Sprintf("Downloaded %s (%.1f MB)", target.tag, float64(verified.size)/(1024*1024)))
				ok("Release signature verified: " + publicKeyHex(verified.signer))
				ok("SHA256 verified: " + verified.sha256[:16] + "...")
				if err := beforeApply(); err != nil {
					return err
				}
				return applyVerifiedUpgrade(verified.tempPath, upgradeApplyOptions{
					current: anvilversion.Version, target: target.tag, installDir: "/opt/anvil", healthTimeout: 300 * time.Second,
					automatic: true, systemdDir: "/etc/systemd/system", runningServices: strictRunningAnvilServices,
					result: &applied, mutationBoundary: boundary,
				})
			})
			return applied, err
		},
		lock: acquireUpgradeLock,
		systemctl: func(args ...string) (string, error) {
			out, err := execSystemctl(args...)
			return strings.TrimSpace(string(out)), err
		},
		unitInfo: func(unit string) (effectiveUnit, error) {
			return queryEffectiveUnit(unit, runSystemdShow)
		},
		hasKeys: func() error {
			keys, err := anvilrelease.TrustedKeys()
			if err != nil {
				return err
			}
			if len(keys) == 0 {
				return anvilrelease.ErrNoTrustedKeys
			}
			return nil
		},
		owner:      func(path string) error { return os.Chown(path, 0, 0) },
		writeState: writeAutoUpdateState,
	}
}

func resolveLatestAutoRelease() (autoLatestRelease, error) {
	return resolveLatestAutoReleaseAt(githubAPI, githubDL, binaryName(), newUpgradeMetadataHTTPClient())
}

func resolveLatestAutoReleaseAt(apiURL, downloadBase, binary string, client *http.Client) (autoLatestRelease, error) {
	metadata, err := fetchLatestReleaseMetadata(client, apiURL)
	if err != nil {
		return autoLatestRelease{}, err
	}
	tag, err := requireAutomaticMetadata(metadata)
	if err != nil {
		safeTag := ""
		if metadata.TagName != nil {
			safeTag = quotedUntrustedTag(*metadata.TagName)
		}
		return autoLatestRelease{Target: releaseTarget{tag: safeTag}}, err
	}
	return autoLatestRelease{
		Target: releaseTargetForTag(tag, binary, downloadBase), PublishedAt: *metadata.PublishedAt,
		Prerelease: *metadata.Prerelease, Draft: *metadata.Draft, ServerDate: metadata.ServerDate, Source: "hosted",
	}, nil
}

func runAutomaticUpdate(delay time.Duration, deps autoUpdateDeps) autoRunResult {
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		return autoRunResult{Result: "failed", Message: "take upgrade lock: " + err.Error()}
	}
	if !acquired {
		return autoRunResult{Result: "busy", Message: "another anvil upgrade is running"}
	}
	defer unlock()
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		return autoRunResult{Result: "needs_attention", Message: err.Error() + "; the state may hide an interrupted upgrade"}
	}
	decisionAt := deps.now().UTC()
	pruneAutoFirstSeen(&state, deps.current, decisionAt)

	if state.Installing != nil {
		return autoRunResult{
			Result: "needs_attention", Release: state.Installing.Release,
			Message: fmt.Sprintf("an interrupted installation of %s from %s was recorded; check the services with 'anvil doctor', then run 'sudo anvil upgrade auto on'", state.Installing.Release, state.Installing.From),
		}
	}

	if state.NeedsAttention != nil {
		return finishAutoRun(&state, autoRunResult{
			Result:  "needs_attention",
			Message: state.NeedsAttention.Reason + "; run 'sudo anvil upgrade auto on' after correcting it",
		}, deps.now().UTC(), deps, false)
	}

	release, err := deps.resolve()
	decisionAt = deps.now().UTC()
	deps.discoveryStatus = release.DiscoveryConfigStatus
	deps.discoveryPartial = release.Discovery.Incomplete
	deps.discoveryBound = release.Discovery.IncompleteBound
	if err != nil {
		return finishAutoRun(&state, autoRunResult{Result: "failed", Release: release.Target.tag, Message: "resolve latest release: " + err.Error()}, deps.now().UTC(), deps, false)
	}
	tag := release.Target.tag
	if err := anvilrelease.ValidTag(tag); err != nil {
		safeTag := quotedUntrustedTag(tag)
		return failAutoRun(&state, safeTag, "latest release tag "+safeTag+" is invalid: "+err.Error(), deps)
	}
	if release.ServerDate.IsZero() {
		return failAutoRun(&state, tag, "discovery response is missing a valid Date header", deps)
	}
	clockDifference := decisionAt.Sub(release.ServerDate.UTC())
	if clockDifference < 0 {
		clockDifference = -clockDifference
	}
	if clockDifference > time.Hour {
		return failAutoRun(&state, tag, fmt.Sprintf("this server's clock differs from the discovery source by %s; fix the clock", clockDifference.Round(time.Second)), deps)
	}
	if state.Failure != nil && state.Failure.Release != tag {
		if comparison, compareErr := semverCompare(tag, state.Failure.Release); compareErr == nil && comparison > 0 {
			state.Failure = nil
		}
	}
	if state.Failure != nil && state.Failure.Release == tag {
		if next, parseErr := time.Parse(time.RFC3339, state.Failure.NextTryAt); parseErr == nil && decisionAt.Before(next) {
			return finishAutoRun(&state, autoRunResult{Result: "backing_off", Release: tag, Message: "retry after " + formatAutoTime(next)}, deps.now().UTC(), deps, false)
		}
	}
	if release.Prerelease {
		return failAutoRun(&state, tag, "latest release is marked prerelease", deps)
	}
	if release.Draft {
		return failAutoRun(&state, tag, "latest release is marked draft", deps)
	}
	comparison, err := semverCompare(tag, deps.current)
	if err != nil {
		return failAutoRun(&state, tag, "compare release versions: "+err.Error(), deps)
	}
	currentParts, err := parseSemverParts(deps.current)
	if err != nil {
		return failAutoRun(&state, tag, "parse current version: "+err.Error(), deps)
	}
	latestParts, err := parseSemverParts(tag)
	if err != nil {
		return failAutoRun(&state, tag, "parse latest version: "+err.Error(), deps)
	}
	var firstSeen time.Time
	if comparison > 0 {
		firstSeen = firstSeenForRelease(&state, deps.current, tag, decisionAt)
	}
	publishedAt, err := time.Parse(time.RFC3339, release.PublishedAt)
	if err != nil {
		return failAutoRun(&state, tag, "latest release has missing or invalid published_at", deps)
	}
	if latestParts[0] > currentParts[0] {
		return finishAutoRun(&state, autoRunResult{Result: "held_major", Release: tag, Message: "new major versions require a manual upgrade"}, deps.now().UTC(), deps, false)
	}
	if comparison <= 0 {
		state.Failure = nil
		return finishAutoRun(&state, autoRunResult{Result: "up_to_date", Release: tag, Message: "running version is equal to or newer than latest"}, deps.now().UTC(), deps, false)
	}

	if delay > 0 && publishedAt.After(decisionAt) {
		publishedAt = decisionAt
	}
	if firstSeen.After(publishedAt) {
		publishedAt = firstSeen
	}
	eligibleAt := publishedAt.Add(delay).UTC()
	if decisionAt.Before(eligibleAt) {
		return finishAutoRun(&state, autoRunResult{Result: "waiting", Release: tag, EligibleAt: &eligibleAt, Message: "release delay has not elapsed"}, deps.now().UTC(), deps, false)
	}
	if skipped, found := isSkipped(state, tag); found {
		return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: skipped.Reason}, deps.now().UTC(), deps, false)
	}
	if err := deps.inspect(release.Target); err != nil {
		return failAutoRun(&state, tag, "release signature pre-check failed: "+err.Error(), deps)
	}
	if deps.preflight != nil {
		if err := deps.preflight(); err != nil {
			return failAutoRun(&state, tag, "automatic-upgrade health preflight failed: "+err.Error(), deps)
		}
	}
	installingWritten := false
	beforeApply := func() error {
		state.Installing = &autoInstalling{Release: tag, From: deps.current, StartedAt: formatAutoTime(deps.now().UTC())}
		if err := writeAutoState(deps, state); err != nil {
			state.Installing = nil
			return fmt.Errorf("record installation in progress: %w", err)
		}
		installingWritten = true
		return nil
	}
	applied, err := deps.upgrade(release.Target, false, beforeApply, deps.mutationBoundary)
	if err == nil && !installingWritten {
		return failAutoRun(&state, tag, "installer did not record installation in progress", deps)
	}
	if installingWritten {
		state.Installing = nil
	}
	if err != nil {
		var binaryErr *newBinaryCheckError
		var rollbackErr *cleanRollbackError
		switch {
		case errors.As(err, &binaryErr):
			rememberSkipped(&state, tag, err.Error(), deps.now().UTC())
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: err.Error()}, deps.now().UTC(), deps, installingWritten)
		case errors.As(err, &rollbackErr):
			rememberSkipped(&state, tag, err.Error(), deps.now().UTC())
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: err.Error()}, deps.now().UTC(), deps, installingWritten)
		case installingWritten || applied.installBegan:
			eventAt := deps.now().UTC()
			state.NeedsAttention = &autoNeedsAttention{Reason: err.Error(), At: formatAutoTime(eventAt)}
			return finishAutoRun(&state, autoRunResult{Result: "needs_attention", Release: tag, Message: err.Error()}, eventAt, deps, true)
		default:
			return failAutoRun(&state, tag, err.Error(), deps)
		}
	}

	state.Failure = nil
	result := "installed"
	message := "upgrade installed successfully"
	if applied.doctorWarnings || applied.warnings {
		result = "installed_with_warnings"
		message = "upgrade installed with warnings"
	}
	eventAt := deps.now().UTC()
	state.LastInstalled = &autoLastInstalled{Release: tag, At: formatAutoTime(eventAt)}
	return finishAutoRun(&state, autoRunResult{Result: result, Release: tag, Message: message}, eventAt, deps, true)
}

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
	state.LastRun = &autoLastRun{At: formatAutoTime(eventAt), Result: result.Result, Release: result.Release, EligibleAt: eligible, Message: result.Message, DiscoveryConfigStatus: result.DiscoveryConfigStatus, DiscoveryIncomplete: result.DiscoveryIncomplete, DiscoveryBound: result.DiscoveryBound}
	if err := writeAutoState(deps, *state); err != nil {
		message := result.Message + "; persist automatic-update outcome: " + err.Error()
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

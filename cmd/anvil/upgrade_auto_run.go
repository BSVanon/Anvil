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

var errAutomaticPolicyDisabled = errors.New("automatic-update policy is off")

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
	upgrade          func(releaseTarget, bool, func() error, func(func() error) error, func(string)) (upgradeApplyResult, error)
	lock             func(string) (func(), bool, error)
	systemctl        func(...string) (string, error)
	timerState       func(context.Context) (string, error)
	unitInfo         func(string) (effectiveUnit, error)
	lookupUser       func(string) (int, int, error)
	hasKeys          func() error
	owner            func(string) error
	writeState       func(string, autoUpdateState, updatepolicy.RootScope) error
	commitInstall    func(func() error) error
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
		upgrade: func(target releaseTarget, allowUnsigned bool, beforeApply func() error, commitInstall func(func() error) error, boundary func(string)) (upgradeApplyResult, error) {
			if target.manifestTxid != "" {
				return installAutomaticChainRelease(target, beforeApply, commitInstall, boundary)
			}
			step("Downloading and verifying release")
			var applied upgradeApplyResult
			_, err := verifyReleaseThen(target, "", allowUnsigned, artifactDeps, func(verified verifiedRelease) error {
				ok(fmt.Sprintf("Downloaded %s (%.1f MB)", target.tag, float64(verified.size)/(1024*1024)))
				ok("Release signature verified")
				ok("SHA256 verified")
				return applyVerifiedUpgrade(verified.tempPath, upgradeApplyOptions{
					current: anvilversion.Version, target: target.tag, installDir: "/opt/anvil", healthTimeout: 300 * time.Second,
					automatic: true, systemdDir: "/etc/systemd/system", runningServices: strictRunningAnvilServices,
					result: &applied, beforeInstall: beforeApply, commitInstall: commitInstall, mutationBoundary: boundary,
				})
			})
			return applied, err
		},
		lock: acquireUpgradeLock,
		systemctl: func(args ...string) (string, error) {
			out, err := execSystemctl(args...)
			return strings.TrimSpace(string(out)), err
		},
		timerState: readAutomaticTimerState,
		unitInfo: func(unit string) (effectiveUnit, error) {
			return queryEffectiveUnit(unit, runSystemdShow)
		},
		lookupUser: lookupUnitUser,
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

func runAutomaticUpdate(delay time.Duration, deps autoUpdateDeps) (observation autoRunResult) {
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		return autoRunResult{Result: "failed", Message: upgradeDiagnostic("take upgrade lock", err)}
	}
	if !acquired {
		return autoRunResult{Result: "busy", Message: "another anvil upgrade is running"}
	}
	defer unlock()
	state, err := readAutoUpdateState(deps.paths.statePath, deps.scope)
	if err != nil {
		return autoRunResult{Result: "needs_attention", Message: upgradeDiagnostic("read automatic-update state", err) + "; the state may hide an interrupted upgrade"}
	}
	decisionAt := deps.now().UTC()
	pruneAutoFirstSeen(&state, deps.current, decisionAt)

	if state.Installing != nil {
		return autoRunResult{
			Result: "needs_attention", Release: state.Installing.Release,
			Message: "an interrupted installation was recorded; check the services with 'anvil doctor', then run 'sudo anvil upgrade auto on'",
		}
	}

	if state.NeedsAttention != nil {
		return finishAutoRun(&state, autoRunResult{
			Result:  "needs_attention",
			Message: "a previous installation needs attention; run 'sudo anvil upgrade auto on' after correcting it",
		}, deps.now().UTC(), deps, false)
	}

	release, err := deps.resolve()
	decisionAt = deps.now().UTC()
	deps.discoveryStatus = release.DiscoveryConfigStatus
	deps.discoveryPartial = release.Discovery.Incomplete
	deps.discoveryBound = release.Discovery.IncompleteBound
	if err != nil {
		return finishAutoRun(&state, autoRunResult{Result: "failed", Release: release.Target.tag, Message: automaticDiscoveryDiagnostic(err)}, deps.now().UTC(), deps, false)
	}
	tag := release.Target.tag
	if err := anvilrelease.ValidTag(tag); err != nil {
		return failAutoRun(&state, quotedUntrustedTag(tag), upgradeDiagnostic("invalid latest release tag; expected vMAJOR.MINOR.PATCH", err), deps)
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
		return failAutoRun(&state, tag, upgradeDiagnostic("compare release versions", err), deps)
	}
	currentParts, err := parseSemverParts(deps.current)
	if err != nil {
		return failAutoRun(&state, tag, upgradeDiagnostic("parse current version", err), deps)
	}
	latestParts, err := parseSemverParts(tag)
	if err != nil {
		return failAutoRun(&state, tag, upgradeDiagnostic("parse latest version", err), deps)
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
	defer func() {
		if observation.Release == tag {
			observation.EligibleAt = &eligibleAt
		}
	}()
	if _, found := isSkipped(state, tag); found {
		return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: "release previously skipped; inspect the node with sudo anvil doctor"}, deps.now().UTC(), deps, false)
	}
	if decisionAt.Before(eligibleAt) {
		return finishAutoRun(&state, autoRunResult{Result: "waiting", Release: tag, EligibleAt: &eligibleAt, Message: "release delay has not elapsed"}, deps.now().UTC(), deps, false)
	}
	if err := deps.inspect(release.Target); err != nil {
		return failAutoRun(&state, tag, upgradeDiagnostic("release signature pre-check failed", err), deps)
	}
	if deps.preflight != nil {
		if err := deps.preflight(); err != nil {
			return failAutoRun(&state, tag, upgradeDiagnostic("automatic-upgrade health preflight failed", err), deps)
		}
	}
	installingWritten := false
	beforeApply := func() error {
		state.Installing = &autoInstalling{Release: tag, From: deps.current, StartedAt: formatAutoTime(deps.now().UTC())}
		if err := writeAutoState(deps, state); err != nil {
			state.Installing = nil
			return newUpgradeDiagnosticError(upgradeDiagnostic("record installation in progress", err), err)
		}
		installingWritten = true
		return nil
	}
	applied, err := deps.upgrade(release.Target, false, beforeApply, deps.commitInstall, deps.mutationBoundary)
	if err == nil && !installingWritten {
		return failAutoRun(&state, tag, "installer did not record installation in progress", deps)
	}
	if installingWritten {
		state.Installing = nil
	}
	if err != nil {
		if errors.Is(err, errAutomaticPolicyDisabled) {
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "disabled", Message: "automatic updates were disabled before binary replacement"}, deps.now().UTC(), deps, false)
		}
		var binaryErr *newBinaryCheckError
		var rollbackErr *cleanRollbackError
		switch {
		case errors.As(err, &binaryErr):
			rememberSkipped(&state, tag, "release_skipped", deps.now().UTC())
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: automaticInstallFailureMessage(err)}, deps.now().UTC(), deps, installingWritten)
		case errors.As(err, &rollbackErr):
			rememberSkipped(&state, tag, "release_skipped", deps.now().UTC())
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: automaticInstallFailureMessage(err)}, deps.now().UTC(), deps, installingWritten)
		case installingWritten || applied.installBegan:
			eventAt := deps.now().UTC()
			state.NeedsAttention = &autoNeedsAttention{Reason: "installation_needs_attention", At: formatAutoTime(eventAt)}
			return finishAutoRun(&state, autoRunResult{Result: "needs_attention", Release: tag, Message: automaticInstallFailureMessage(err)}, eventAt, deps, true)
		default:
			return failAutoRun(&state, tag, automaticInstallFailureMessage(err), deps)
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

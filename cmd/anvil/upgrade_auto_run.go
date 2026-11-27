package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	anvilrelease "github.com/BSVanon/Anvil/internal/release"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

const (
	defaultAutoUpdateDelay = 24 * time.Hour
	maxAutoUpdateDelay     = 720 * time.Hour
)

var stableReleaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

type autoUpdatePaths struct {
	systemdDir string
	statePath  string
	lockPath   string
}

var productionAutoUpdatePaths = autoUpdatePaths{
	systemdDir: "/etc/systemd/system",
	statePath:  "/var/lib/anvil_upgrade/state.json",
	lockPath:   "/run/anvil_upgrade.lock",
}

type autoLatestRelease struct {
	Target      releaseTarget
	PublishedAt string
	Prerelease  bool
	Draft       bool
}

type autoUpdateDeps struct {
	paths     autoUpdatePaths
	now       func() time.Time
	current   string
	resolve   func() (autoLatestRelease, error)
	inspect   func(releaseTarget) error
	upgrade   func(releaseTarget, bool) (upgradeApplyResult, error)
	lock      func(string) (func(), bool, error)
	systemctl func(...string) (string, error)
	hasKeys   func() error
	owner     func(string) error
}

type autoRunResult struct {
	Result     string
	Release    string
	EligibleAt *time.Time
	Message    string
}

func productionAutoUpdateDeps() autoUpdateDeps {
	artifactDeps := productionUpgradeArtifactDeps()
	return autoUpdateDeps{
		paths:   productionAutoUpdatePaths,
		now:     time.Now,
		current: anvilversion.Version,
		resolve: resolveLatestAutoRelease,
		inspect: func(target releaseTarget) error {
			_, err := inspectReleaseSignature(target, artifactDeps)
			return err
		},
		upgrade: func(target releaseTarget, allowUnsigned bool) (upgradeApplyResult, error) {
			step("Downloading and verifying release")
			var applied upgradeApplyResult
			_, err := verifyReleaseThen(target, "", allowUnsigned, artifactDeps, func(verified verifiedRelease) error {
				ok(fmt.Sprintf("Downloaded %s (%.1f MB)", target.tag, float64(verified.size)/(1024*1024)))
				ok("Release signature verified: " + publicKeyHex(verified.signer))
				ok("SHA256 verified: " + verified.sha256[:16] + "...")
				var applyErr error
				applied, applyErr = applyVerifiedUpgrade(verified.tempPath, upgradeApplyOptions{
					current: anvilversion.Version, target: target.tag, installDir: "/opt/anvil", healthTimeout: 300 * time.Second,
				})
				return applyErr
			})
			return applied, err
		},
		lock: acquireUpgradeLock,
		systemctl: func(args ...string) (string, error) {
			out, err := execSystemctl(args...)
			return strings.TrimSpace(string(out)), err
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
		owner: func(path string) error { return os.Chown(path, 0, 0) },
	}
}

func resolveLatestAutoRelease() (autoLatestRelease, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(githubAPI)
	if err != nil {
		return autoLatestRelease{}, fmt.Errorf("GitHub API request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return autoLatestRelease{}, fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}
	var payload struct {
		TagName     string `json:"tag_name"`
		PublishedAt string `json:"published_at"`
		Prerelease  bool   `json:"prerelease"`
		Draft       bool   `json:"draft"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return autoLatestRelease{}, fmt.Errorf("parse GitHub response: %w", err)
	}
	if payload.TagName == "" {
		return autoLatestRelease{}, errors.New("no releases found on GitHub")
	}
	binary := binaryName()
	base := strings.TrimRight(githubDL, "/") + "/" + payload.TagName + "/"
	target := releaseTarget{
		tag:          payload.TagName,
		binaryName:   binary,
		binaryURL:    base + binary,
		checksumsURL: base + "checksums.txt",
		signatureURL: base + "checksums.txt.sig",
	}
	return autoLatestRelease{Target: target, PublishedAt: payload.PublishedAt, Prerelease: payload.Prerelease, Draft: payload.Draft}, nil
}

func runAutomaticUpdate(delay time.Duration, deps autoUpdateDeps) autoRunResult {
	now := deps.now().UTC()
	state, err := readAutoUpdateState(deps.paths.statePath)
	if err != nil {
		return autoRunResult{Result: "failed", Message: err.Error()}
	}
	unlock, acquired, err := deps.lock(deps.paths.lockPath)
	if err != nil {
		return finishAutoRun(&state, autoRunResult{Result: "failed", Message: "take upgrade lock: " + err.Error()}, now, deps)
	}
	if !acquired {
		return finishAutoRun(&state, autoRunResult{Result: "busy", Message: "another anvil upgrade is running"}, now, deps)
	}
	defer unlock()

	if state.NeedsAttention != nil {
		return finishAutoRun(&state, autoRunResult{
			Result:  "needs_attention",
			Message: state.NeedsAttention.Reason + "; run 'sudo anvil upgrade auto on' after correcting it",
		}, now, deps)
	}

	release, err := deps.resolve()
	if err != nil {
		return failAutoRun(&state, "", "resolve latest release: "+err.Error(), now, deps)
	}
	tag := release.Target.tag
	if state.Failure != nil && state.Failure.Release != tag && semverCompare(tag, state.Failure.Release) > 0 {
		state.Failure = nil
	}
	if state.Failure != nil && state.Failure.Release == tag {
		if next, parseErr := time.Parse(time.RFC3339, state.Failure.NextTryAt); parseErr == nil && now.Before(next) {
			return finishAutoRun(&state, autoRunResult{Result: "backing_off", Release: tag, Message: "retry after " + formatAutoTime(next)}, now, deps)
		}
	}
	if !stableReleaseTag.MatchString(tag) {
		return failAutoRun(&state, tag, "latest release tag is not a stable vMAJOR.MINOR.PATCH tag", now, deps)
	}
	if release.Prerelease {
		return failAutoRun(&state, tag, "latest release is marked prerelease", now, deps)
	}
	if release.Draft {
		return failAutoRun(&state, tag, "latest release is marked draft", now, deps)
	}
	publishedAt, err := time.Parse(time.RFC3339, release.PublishedAt)
	if err != nil {
		return failAutoRun(&state, tag, "latest release has missing or invalid published_at", now, deps)
	}

	comparison := semverCompare(tag, deps.current)
	currentParts, latestParts := parseVersion(deps.current), parseVersion(tag)
	if latestParts[0] > currentParts[0] {
		return finishAutoRun(&state, autoRunResult{Result: "held_major", Release: tag, Message: "new major versions require a manual upgrade"}, now, deps)
	}
	if comparison <= 0 {
		return finishAutoRun(&state, autoRunResult{Result: "up_to_date", Release: tag, Message: "running version is equal to or newer than latest"}, now, deps)
	}

	eligibleAt := publishedAt.Add(delay).UTC()
	if now.Before(eligibleAt) {
		return finishAutoRun(&state, autoRunResult{Result: "waiting", Release: tag, EligibleAt: &eligibleAt, Message: "release delay has not elapsed"}, now, deps)
	}
	if skipped, found := isSkipped(state, tag); found {
		return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: skipped.Reason}, now, deps)
	}
	if err := deps.inspect(release.Target); err != nil {
		return failAutoRun(&state, tag, "release signature pre-check failed: "+err.Error(), now, deps)
	}
	applied, err := deps.upgrade(release.Target, false)
	if err != nil {
		var binaryErr *newBinaryCheckError
		var rollbackErr *cleanRollbackError
		switch {
		case errors.As(err, &binaryErr):
			rememberSkipped(&state, tag, err.Error(), now)
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: err.Error()}, now, deps)
		case errors.As(err, &rollbackErr):
			rememberSkipped(&state, tag, err.Error(), now)
			state.Failure = nil
			return finishAutoRun(&state, autoRunResult{Result: "skipped", Release: tag, Message: err.Error()}, now, deps)
		case applied.installBegan:
			state.NeedsAttention = &autoNeedsAttention{Reason: err.Error(), At: formatAutoTime(now)}
			return finishAutoRun(&state, autoRunResult{Result: "needs_attention", Release: tag, Message: err.Error()}, now, deps)
		default:
			return failAutoRun(&state, tag, err.Error(), now, deps)
		}
	}

	state.Failure = nil
	result := "installed"
	message := "upgrade installed successfully"
	if applied.doctorWarnings {
		result = "installed_with_warnings"
		message = "upgrade installed; doctor reported unresolved issues"
	}
	state.LastInstalled = &autoLastInstalled{Release: tag, At: formatAutoTime(now)}
	return finishAutoRun(&state, autoRunResult{Result: result, Release: tag, Message: message}, now, deps)
}

func failAutoRun(state *autoUpdateState, release, message string, now time.Time, deps autoUpdateDeps) autoRunResult {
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
	state.Failure = &autoFailureState{Release: release, Count: count, NextTryAt: formatAutoTime(now.Add(time.Duration(hours) * time.Hour))}
	return finishAutoRun(state, autoRunResult{Result: "failed", Release: release, Message: message}, now, deps)
}

func finishAutoRun(state *autoUpdateState, result autoRunResult, now time.Time, deps autoUpdateDeps) autoRunResult {
	var eligible *string
	if result.EligibleAt != nil {
		formatted := formatAutoTime(*result.EligibleAt)
		eligible = &formatted
	}
	state.LastRun = &autoLastRun{At: formatAutoTime(now), Result: result.Result, Release: result.Release, EligibleAt: eligible, Message: result.Message}
	if err := writeAutoUpdateState(deps.paths.statePath, *state, deps.owner); err != nil {
		return autoRunResult{Result: "failed", Release: result.Release, Message: "write automatic-update state: " + err.Error()}
	}
	return result
}

func semverCompare(a, b string) int {
	ap, bp := parseVersion(a), parseVersion(b)
	for i := 0; i < 3; i++ {
		if ap[i] < bp[i] {
			return -1
		}
		if ap[i] > bp[i] {
			return 1
		}
	}
	return 0
}

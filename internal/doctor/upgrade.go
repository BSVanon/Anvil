package doctor

import (
	"context"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// UpgradeRelease includes a newer release seen by the automatic updater, for
// example when its chain discovery found a release unavailable to the probe.
func UpgradeRelease(latest string, observed *updatepolicy.Observed, now time.Time, running string) string {
	if observed != nil &&
		(observed.Result == "held_major" || (latest == "" && observed.Result == "skipped") ||
			(waitingUpgrade(observed) && freshUpgradeObservation(observed, now))) &&
		versionNewer(observed.LatestVersion, running) &&
		(latest == "" || versionNewer(observed.LatestVersion, latest)) {
		return observed.LatestVersion
	}
	return latest
}

func freshUpgradeObservation(observed *updatepolicy.Observed, now time.Time) bool {
	if observed == nil {
		return false
	}
	checked := time.Unix(observed.CheckedAt, 0)
	return !checked.After(now.Add(5*time.Minute)) && now.Sub(checked) < 2*time.Hour
}

func waitingUpgrade(observed *updatepolicy.Observed) bool {
	return observed.Effective.Enabled && (observed.Result == "waiting_delay" || observed.Result == "waiting")
}

// ScheduledUpgrade reports whether a fresh root observation is waiting to
// install the release under the current effective policy.
func ScheduledUpgrade(ctx context.Context, observed *updatepolicy.Observed, now time.Time, running, latest string, policyCurrent func(context.Context, updatepolicy.Effective) bool) (bool, string) {
	if !freshUpgradeObservation(observed, now) || !waitingUpgrade(observed) {
		return false, ""
	}
	if observed.LatestVersion == "" || strings.TrimPrefix(observed.LatestVersion, "v") != strings.TrimPrefix(latest, "v") {
		return false, ""
	}
	current, currentOK := versionParts(running)
	candidate, candidateOK := versionParts(latest)
	if !currentOK || !candidateOK || current[0] != candidate[0] || policyCurrent == nil || !policyCurrent(ctx, observed.Effective) {
		return false, ""
	}
	return true, observed.EligibleAt
}

const manualUpgradeAdvice = "run: sudo anvil upgrade"

func UpgradeAdvice(automatic bool, eligibleAt string) string {
	if !automatic {
		return manualUpgradeAdvice
	}
	if eligibleAt == "" {
		return "installs automatically at the next timer run"
	}
	return "installs automatically after " + eligibleAt
}

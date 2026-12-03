package main

import (
	"errors"
	"sort"

	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

var errAutomaticPolicyLock = errors.New("automatic-update policy lock unavailable")

// automaticPolicyLockedHook is a test synchronization point inside all desired
// locks, immediately before the final effective-policy read.
var automaticPolicyLockedHook func()

func commitAutomaticUpgrade(deps autoUpdateDeps, commit func() error) error {
	judgments, err := judgeNodeUnits(deps)
	if err != nil {
		return errAutomaticPolicyLock
	}
	var targets []autoServiceTarget
	for _, judgment := range judgments {
		if judgment.Reason == "" {
			targets = append(targets, judgment.Target)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].DataDir == targets[j].DataDir {
			return targets[i].Service < targets[j].Service
		}
		return targets[i].DataDir < targets[j].DataDir
	})

	var unlocks []func()
	lockedDirs := make(map[string]struct{}, len(targets))
	defer func() {
		for index := len(unlocks) - 1; index >= 0; index-- {
			unlocks[index]()
		}
	}()
	for _, target := range targets {
		if _, exists := lockedDirs[target.DataDir]; exists {
			continue
		}
		unlock, err := deps.scope.LockDesired(target.DataDir, target.UID)
		if err != nil {
			return errAutomaticPolicyLock
		}
		lockedDirs[target.DataDir] = struct{}{}
		unlocks = append(unlocks, unlock)
	}
	if automaticPolicyLockedHook != nil {
		automaticPolicyLockedHook()
	}

	var candidates []autoPolicyCandidate
	for _, target := range targets {
		desired, reason, _ := deps.scope.ReadDesired(target.DataDir, target.UID, deps.now().UTC())
		if reason == updatepolicy.ReasonValid {
			candidates = append(candidates, autoPolicyCandidate{Target: target, Desired: desired})
		}
	}
	policy, found := effectiveAutomaticPolicy(candidates)
	if !found || !policy.Desired.Enabled {
		return errAutomaticPolicyDisabled
	}
	if commit == nil {
		return errors.New("binary rename callback is missing")
	}
	return commit()
}

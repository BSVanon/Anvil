package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/updatepolicy"
)

// rootObservationRefusal is the fixed answer to a run without root.
const rootObservationRefusal = "anvil doctor --write-root-observation requires root (use sudo)"

// rootObservationSupported keeps the writer and its units to Linux, where
// systemd runs the node units.
var rootObservationSupported = runtime.GOOS == "linux"

func cmdDoctorWriteRootObservation() {
	if effectiveUID() != 0 {
		fatal(rootObservationRefusal)
	}
	if err := writeRootObservations(productionRootDoctorDeps(), time.Now()); err != nil {
		fatal(fmt.Sprintf("root observation write failed. Check the doctor observation service (%s)", netguard.ErrorClass(err)))
	}
}

// rootDoctorDepsProvider is the probes a root doctor run observes with; tests
// replace it.
var rootDoctorDepsProvider = productionRootDoctorDeps

// finishDoctorRootObservation runs after a root doctor run. With --yes it
// first installs or refreshes the observation units, as the automatic-update
// units are refreshed by the doctor run of sudo anvil upgrade; then it writes
// every node's file at once, so the first rows never wait for the timer. It
// writes nothing on standard output, so the doctor's report is unchanged.
func finishDoctorCommandObservation(options doctorOptions) {
	if !options.upgradeJournal {
		finishDoctorRootObservation(!options.reportJSON && options.yes)
	} else if !options.reportJSON {
		finishDoctorRootObservationWithWarnings(options.yes, writeUpgradeObservationWarning)
	}
}

func finishDoctorRootObservation(installUnits bool) {
	finishDoctorRootObservationWithWarnings(installUnits, func(operation string, err error) {
		fmt.Fprintf(os.Stderr, "%s: %v\n", operation, err)
	})
}

func finishDoctorRootObservationWithWarnings(installUnits bool, reportFailure func(string, error)) {
	if effectiveUID() != 0 || !rootObservationSupported {
		return
	}
	deps := rootDoctorDepsProvider()
	if installUnits {
		if err := installDoctorObserveUnits(deps.auto); err != nil {
			reportFailure("doctor observation units", err)
		}
	}
	if err := writeRootObservations(deps, time.Now()); err != nil {
		reportFailure("doctor root observation", err)
	}
}

// installDoctorObserveUnitsAndObserve is the deploy path's install: once
// the units are in place it writes every node's file at once, so a freshly
// deployed box shows its root rows without waiting for the timer's first run.
func installDoctorObserveUnitsAndObserve(deps rootDoctorDeps, now time.Time) error {
	if err := installDoctorObserveUnits(deps.auto); err != nil {
		return err
	}
	if !rootObservationSupported {
		return nil
	}
	if err := writeRootObservations(deps, now); err != nil {
		return fmt.Errorf("first observation: %w", err)
	}
	return nil
}

// rootObservationNodes is every node unit on the box with the config path
// its unit file names, using the upgrade's node-unit enumeration without
// recording a judgment. A unit whose file root cannot trust names no config
// path and is skipped.
func rootObservationNodes(deps autoUpdateDeps) ([]rootDoctorNode, []autoServiceTarget, error) {
	judgments, err := inspectNodeUnits(deps, false)
	if err != nil && !errors.Is(err, errNodeUnitQuery) {
		return nil, nil, err
	}
	var nodes []rootDoctorNode
	var targets []autoServiceTarget
	for _, judgment := range judgments {
		target := judgment.Target
		if judgment.Reason != "" {
			if judgment.file == nil {
				continue
			}
			target = *judgment.file
		}
		if target.ConfigPath == "" {
			continue
		}
		nodes = append(nodes, rootDoctorNode{Service: judgment.Service, ConfigPath: target.ConfigPath, DataDir: target.DataDir})
		targets = append(targets, target)
	}
	return nodes, targets, nil
}

// writeRootObservations writes one file per node unit, or removes it when the
// node's ops.root_observation is false. It never signals or edits anything
// else.
func writeRootObservations(deps rootDoctorDeps, now time.Time) error {
	nodes, targets, err := rootObservationNodes(deps.auto)
	if err != nil {
		return fmt.Errorf("enumerate node units: %w", err)
	}
	if len(nodes) == 0 {
		return nil
	}
	// A temp file a crashed run left behind goes first; a failure here never
	// holds the write.
	_ = deps.scope.RemoveStaleRootTemps(deps.observationDir, rootObservationTempAge, now)
	box := observeRootDoctorBox(deps)
	var failures []error
	for index, node := range nodes {
		path := doctor.RootObservationPath(deps.observationDir, node.ConfigPath)
		cfg, status, cfgErr := loadRootUpgradeConfiguration(targets[index], deps.auto.scope)
		if cfgErr == nil && !cfg.Ops.RootObservation {
			if err := deps.scope.RemoveRootFile(path); err != nil {
				failures = append(failures, fmt.Errorf("%s: remove: %w", node.Service, err))
			}
			continue
		}
		// The node's own API is asked only through a config that loaded as
		// written: a defaulted one could name another node's port.
		if cfgErr == nil && status == upgradeDiscoveryConfigValid {
			node.APIURL = doctorLocalAPIURL(cfg.Node.APIListen)
		}
		if rootObservationIsNewer(deps.scope, path, now) {
			continue // a run that started later already wrote this node's file
		}
		raw, err := doctor.EncodeRootObservation(rootDoctorResults(deps, box, node), rootObservationSecrets(cfg, node.ConfigPath), now)
		if err == nil {
			err = deps.scope.WriteRootFile(path, raw, 0o644)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", node.Service, err))
		}
	}
	return errors.Join(failures...)
}

// rootObservationTempAge is how old a temp file in the observation directory
// must be before a run removes it as left behind by a crashed run.
const rootObservationTempAge = time.Hour

// rootObservationOverlap bounds how much later than this run another run can
// have started while this one was still going: one timer interval. A file
// dated further ahead is not from such a run (the clock was set back), so it
// is replaced rather than kept until the clock catches up.
const rootObservationOverlap = 15 * time.Minute

// rootObservationIsNewer is true when this node's file, read through the
// same trust checks as the daemon's, was written by a run that started after
// runStart. Last writer does not win: a slow run never replaces a fresher
// file. A missing, untrusted or unreadable file is replaced.
func rootObservationIsNewer(scope updatepolicy.RootScope, path string, runStart time.Time) bool {
	raw, err := scope.ReadRootFile(path, doctor.RootObservationMaxBytes)
	if err != nil {
		return false
	}
	generatedAt, err := doctor.RootObservationGeneratedAt(raw)
	return err == nil && generatedAt > runStart.Unix() && generatedAt <= runStart.Add(rootObservationOverlap).Unix()
}

// rootObservationSecrets is every secret of one node: its configuration's
// secret values, every value of its env file, and the operator token its
// identity derives.
func rootObservationSecrets(cfg *config.Config, configPath string) []string {
	var secrets []string
	if cfg != nil {
		secrets = doctorKnownSecrets(cfg)
	}
	for _, entry := range envFileEntries(configPath) {
		if entry[1] == "" {
			continue
		}
		secrets = append(secrets, entry[1])
		if entry[0] == "ANVIL_IDENTITY_WIF" {
			secrets = append(secrets, config.AuthTokenForWIF(entry[1]))
		}
	}
	return secrets
}

// cliRootObservation is the root-observed rows for the doctored node when
// the report runs as root: the same producer the writer uses.
func cliRootObservation(configPath string, cfg *config.Config) []doctor.Result {
	if effectiveUID() != 0 || !rootObservationSupported {
		return nil
	}
	deps := productionRootDoctorDeps()
	node := rootDoctorNode{Service: guessServiceName(cfg), ConfigPath: configPath, DataDir: cfg.Node.DataDir}
	if nodes, _, err := rootObservationNodes(deps.auto); err == nil {
		for _, candidate := range nodes {
			if candidate.ConfigPath == configPath {
				node = candidate
			}
		}
	}
	node.APIURL = doctorLocalAPIURL(cfg.Node.APIListen)
	return rootDoctorResults(deps, observeRootDoctorBox(deps), node)
}

// rootObservationReader is the daemon's reader: only the file keyed by its
// own config path, through the system root scope's checks.
func rootObservationReader(configPath string) api.RootObservationReader {
	path := doctor.RootObservationPath(doctor.RootObservationDir, configPath)
	return func(now time.Time) ([]doctor.Result, []doctor.Result) {
		return doctor.ReadRootObservation(updatepolicy.SystemRootScope, path, now, nil)
	}
}

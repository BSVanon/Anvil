package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/diagnostics"
)

type upgradeApplyOptions struct {
	current          string
	target           string
	installDir       string
	healthTimeout    time.Duration
	automatic        bool
	systemdDir       string
	runningServices  func() ([]string, error)
	result           *upgradeApplyResult
	beforeInstall    func() error
	commitInstall    func(func() error) error
	mutationBoundary func(string)
}

type upgradeApplyResult struct {
	installBegan   bool
	doctorWarnings bool
	warnings       bool
}

type newBinaryCheckError struct{ err error }

func (e *newBinaryCheckError) Error() string { return e.err.Error() }
func (e *newBinaryCheckError) Unwrap() error { return e.err }

// applyVerifiedUpgrade owns every step after release verification. Its input is
// an already-verified executable, so callers can change verification mechanisms
// without duplicating the risky install/restart/rollback sequence.
func applyVerifiedUpgrade(verifiedPath string, opts upgradeApplyOptions) (returnErr error) {
	result := upgradeApplyResult{}
	defer func() {
		if opts.result != nil {
			*opts.result = result
		}
	}()
	latestClean := strings.TrimPrefix(opts.target, "v")
	if opts.systemdDir == "" {
		opts.systemdDir = "/etc/systemd/system"
	}

	step("Verifying new binary")
	out, err := combinedOutputWithTimeout(newBinaryHelpTimeout, verifiedPath, "help")
	if err != nil {
		return &newBinaryCheckError{err: fmt.Errorf("new binary failed to run: %v\n%s", err, string(out))}
	}
	ok("Binary verified")

	step("Checking running services")
	var services []string
	if opts.runningServices != nil {
		services, err = opts.runningServices()
		if err != nil {
			return fmt.Errorf("enumerate running anvil services: %w", err)
		}
	} else {
		services = runningAnvilServices()
	}
	if len(services) > 0 {
		fmt.Printf("    running: %s\n", strings.Join(services, ", "))
	} else {
		fmt.Println("    no anvil services running")
	}
	var endpoints, markerPaths map[string]string
	if opts.automatic {
		var configFailures map[string]error
		endpoints, markerPaths, configFailures = serviceHealthEndpoints(opts.systemdDir, services)
		if len(configFailures) > 0 {
			for _, svc := range services {
				if configErr := configFailures[svc]; configErr != nil {
					fmt.Printf("    %s: not checked: %v\n", svc, configErr)
				}
			}
			return errors.New("automatic upgrade requires readable health configuration for every running service")
		}
	}

	step("Installing binary")
	if opts.beforeInstall != nil {
		if err := opts.beforeInstall(); err != nil {
			return err
		}
	}
	prepared, err := prepareUpgradeBinary(verifiedPath, opts.installDir, "/usr/local/bin/anvil")
	if err != nil {
		return err
	}
	defer prepared.cleanup()
	result.installBegan = true
	if opts.commitInstall != nil {
		err = opts.commitInstall(prepared.commit)
	} else {
		err = prepared.commit()
	}
	if err != nil {
		return err
	}
	prepared.finishSymlink()
	state := prepared.state
	noteUpgradeMutation(opts.mutationBoundary, "binary_installed")
	destBin, backupBin, backedUp := state.destination, state.backup, state.backupAvailable
	ok("Binary installed: " + destBin)

	// Stop units first, then sweep processes systemd no longer tracks. This
	// releases LevelDB locks before migrations and restart.
	if stopUpgradeServices(services, runSystemctl, opts.mutationBoundary) {
		result.warnings = true
	}
	if len(services) > 0 {
		time.Sleep(time.Second)
		for _, svc := range services {
			killZombieOnPort(apiPort(strings.TrimPrefix(svc, "anvil-")))
		}
		ok("Services stopped")
	}
	orphans, findErr := findUpgradeOrphans()
	if findErr == nil && len(orphans) > 0 {
		for _, orphan := range orphans {
			fmt.Printf("    killing orphan anvil PID %d (%s)\n", orphan.PID, truncateCmd(orphan.CmdLine, 70))
			if killErr := diagnostics.KillOrphan(orphan); killErr != nil {
				fmt.Printf("    WARNING: failed to kill orphan PID %d: %v\n", orphan.PID, killErr)
			}
		}
	}

	if added := ensureExecStartPreHookIn(opts.systemdDir); added > 0 {
		noteUpgradeMutation(opts.mutationBoundary, "exec_start_pre_units_rewritten")
		if reloadErr := runSystemctl("daemon-reload"); reloadErr != nil {
			fmt.Printf("    WARNING: systemctl daemon-reload failed: %v\n", reloadErr)
			result.warnings = true
		}
		fmt.Printf("    added self-heal ExecStartPre hook to %d unit file(s)\n", added)
	}
	if added := ensureGatewayCapabilitiesIn(opts.systemdDir); added > 0 {
		noteUpgradeMutation(opts.mutationBoundary, "gateway_units_rewritten")
		if reloadErr := runSystemctl("daemon-reload"); reloadErr != nil {
			fmt.Printf("    WARNING: systemctl daemon-reload failed: %v\n", reloadErr)
			result.warnings = true
		}
		fmt.Printf("    added gateway bind capabilities to %d unit file(s)\n", added)
	}

	migrationRan := false
	if needsV3Migrate(opts.current, latestClean) {
		step("Migrating overlay storage (v2 → v3)")
		serviceConfigs := extractServiceConfigs(opts.systemdDir, services)
		if len(serviceConfigs) == 0 {
			fmt.Println("    no per-service config paths found in systemd unit files")
			fmt.Println("    Run manually:  sudo anvil overlay-migrate -config <path>")
		} else {
			var migrateFails []string
			migrateUser := serviceRunAsUser(opts.systemdDir, services)
			for _, svc := range services {
				cfgPath, found := serviceConfigs[svc]
				if !found {
					continue
				}
				fmt.Printf("    %s → %s (as user %s)\n", svc, cfgPath, migrateUser)
				cmd := exec.Command("sudo", "-u", migrateUser, destBin, "overlay-migrate", "-config", cfgPath)
				migrationRan = true
				migrationOut, runErr := cmd.CombinedOutput()
				noteUpgradeMutation(opts.mutationBoundary, "migration_completed:"+svc)
				fmt.Print(string(migrationOut))
				if runErr != nil {
					migrateFails = append(migrateFails, svc)
				}
			}
			if len(migrateFails) > 0 {
				fmt.Printf("    overlay-migrate failed for: %s\n", strings.Join(migrateFails, ", "))
				return fmt.Errorf("overlay-migrate failed after a data migration was started; automatic rollback is unsafe because an older binary may not read migrated data\n"+
					"manual intervention required for units: %s\n"+
					"inspect the migration output above and keep the new binary in place while repairing the affected data", strings.Join(migrateFails, ", "))
			}
			ok(fmt.Sprintf("Overlay migrated for %d node(s)", len(serviceConfigs)))
		}
	}

	if len(services) > 0 {
		if endpoints == nil {
			var configFailures map[string]error
			endpoints, markerPaths, configFailures = serviceHealthEndpoints(opts.systemdDir, services)
			for _, svc := range services {
				if configErr, failed := configFailures[svc]; failed {
					fmt.Printf("    %s: not checked: %v\n", svc, configErr)
				}
			}
		}
		step("Restarting services")
		fmt.Printf("    waiting up to %v for configured /status endpoints\n", opts.healthTimeout)
		plan := upgradeRestartPlan{
			services: services, endpoints: endpoints, markerPaths: markerPaths,
			destination: destBin, backup: backupBin, backupAvailable: backedUp,
			migrationRan: migrationRan, timeout: opts.healthTimeout,
			targetVersion: opts.target, previousVersion: opts.current, mutationBoundary: opts.mutationBoundary,
			uncheckedIsWarning: !opts.automatic,
		}
		if restartErr := restartServicesWithHealth(plan, productionUpgradeHealthDeps()); restartErr != nil {
			return restartErr
		}
		if reportRestartedServices(services, endpoints) {
			result.warnings = true
		}
	}

	if backedUp {
		_ = os.Remove(backupBin)
		noteUpgradeMutation(opts.mutationBoundary, "backup_removed")
	}
	step("Running post-upgrade self-heal (anvil doctor --yes)")
	if doctorErr := runWithTimeout(doctorCommandTimeout, destBin, os.Stdout, os.Stderr, "doctor", "--yes"); doctorErr != nil {
		fmt.Printf("    WARNING: post-upgrade doctor reported unresolved issues: %v\n", doctorErr)
		result.doctorWarnings = true
	}
	noteUpgradeMutation(opts.mutationBoundary, "doctor_completed")
	return nil
}

// reportRestartedServices names the units whose health was checked and,
// separately, the restarted units that could not be checked, so an unchecked
// unit is never reported healthy. It returns true when some were unchecked.
func reportRestartedServices(services []string, endpoints map[string]string) bool {
	var checked, unchecked []string
	for _, svc := range services {
		if _, ok := endpoints[svc]; ok {
			checked = append(checked, svc)
		} else {
			unchecked = append(unchecked, svc)
		}
	}
	if len(checked) > 0 {
		ok("Services restarted and healthy: " + strings.Join(checked, ", "))
	}
	if len(unchecked) > 0 {
		fmt.Printf("    WARNING: restarted but not checked (no readable health configuration): %s\n", strings.Join(unchecked, ", "))
	}
	return len(unchecked) > 0
}

func noteUpgradeMutation(boundary func(string), name string) {
	if boundary != nil {
		boundary(name)
	}
}

func stopUpgradeServices(services []string, systemctl func(...string) error, boundary func(string)) (warnings bool) {
	for _, svc := range services {
		if err := systemctl("stop", svc); err != nil {
			fmt.Printf("    WARNING: systemctl stop %s failed: %v\n", svc, err)
			warnings = true
		}
		noteUpgradeMutation(boundary, "service_stop:"+svc)
	}
	return warnings
}

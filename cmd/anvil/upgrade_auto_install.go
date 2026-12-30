package main

import (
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
		if opts.automatic {
			return &newBinaryCheckError{err: err}
		}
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
	if opts.automatic && len(services) > 0 {
		fmt.Printf("    running services: %d\n", len(services))
	} else if len(services) > 0 {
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
					fmt.Printf("    %s\n", upgradeDiagnostic("service not checked; verify the node configuration in the systemd unit", configErr))
				}
			}
			return &upgradeDiagnosticError{message: "automatic upgrade requires readable health configuration for every running service"}
		}
	}

	step("Installing binary")
	if opts.beforeInstall != nil {
		if err := opts.beforeInstall(); err != nil {
			return err
		}
	}
	prepared, err := prepareUpgradeBinary(verifiedPath, opts.installDir, "/usr/local/bin/anvil", opts.automatic)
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
	prepared.finishSymlink(opts.automatic)
	state := prepared.state
	noteUpgradeMutation(opts.mutationBoundary, "binary_installed")
	destBin, backupBin, backedUp := state.destination, state.backup, state.backupAvailable
	if opts.automatic {
		ok("Binary installed")
	} else {
		ok("Binary installed: " + destBin)
	}

	// Stop units first, then sweep processes systemd no longer tracks. This
	// releases LevelDB locks before migrations and restart.
	if stopUpgradeServices(services, runSystemctl, opts.mutationBoundary, opts.automatic) {
		result.warnings = true
	}
	if len(services) > 0 {
		time.Sleep(time.Second)
		for _, svc := range services {
			killZombieOnPort(apiPort(strings.TrimPrefix(svc, "anvil-")), opts.automatic)
		}
		ok("Services stopped")
	}
	orphans, findErr := findUpgradeOrphans()
	if findErr == nil && len(orphans) > 0 {
		cleanUpgradeOrphans(orphans, diagnostics.KillOrphan, opts.automatic)
	}

	if added := ensureExecStartPreHookInWithDiagnostics(opts.systemdDir, opts.automatic); added > 0 {
		noteUpgradeMutation(opts.mutationBoundary, "exec_start_pre_units_rewritten")
		if reloadErr := runSystemctl("daemon-reload"); reloadErr != nil {
			printUpgradeWarning(opts.automatic, "systemctl daemon-reload failed", reloadErr)
			result.warnings = true
		}
		fmt.Printf("    added self-heal ExecStartPre hook to %d unit file(s)\n", added)
	}
	if added := ensureGatewayCapabilitiesInWithDiagnostics(opts.systemdDir, opts.automatic); added > 0 {
		noteUpgradeMutation(opts.mutationBoundary, "gateway_units_rewritten")
		if reloadErr := runSystemctl("daemon-reload"); reloadErr != nil {
			printUpgradeWarning(opts.automatic, "systemctl daemon-reload failed", reloadErr)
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
				if !opts.automatic {
					fmt.Printf("    %s → %s (as user %s)\n", svc, cfgPath, migrateUser)
				}
				cmd := exec.Command("sudo", "-u", migrateUser, destBin, "overlay-migrate", "-config", cfgPath)
				migrationRan = true
				runErr := runUpgradeMigration(cmd, opts.automatic, func() {
					noteUpgradeMutation(opts.mutationBoundary, "migration_completed:"+svc)
				})
				if runErr != nil {
					migrateFails = append(migrateFails, svc)
				}
			}
			if len(migrateFails) > 0 {
				if opts.automatic {
					return &upgradeDiagnosticError{message: fmt.Sprintf("overlay-migrate failed for %d node(s); automatic rollback is unsafe after migration starts; keep the new binary and inspect the affected services", len(migrateFails))}
				}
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
			targetVersion: opts.target, previousVersion: opts.current, mutationBoundary: opts.mutationBoundary, automatic: opts.automatic,
			uncheckedIsWarning: !opts.automatic,
		}
		if restartErr := restartServicesWithHealth(plan, productionUpgradeHealthDeps()); restartErr != nil {
			return restartErr
		}
		if opts.automatic {
			ok(fmt.Sprintf("Services restarted and healthy: %d", len(services)))
		} else if reportRestartedServices(services, endpoints) {
			result.warnings = true
		}
	}

	if backedUp {
		_ = os.Remove(backupBin)
		noteUpgradeMutation(opts.mutationBoundary, "backup_removed")
	}
	result.doctorWarnings = runPostUpgradeDoctor(destBin, opts.automatic, doctorCommandTimeout)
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

func stopUpgradeServices(services []string, systemctl func(...string) error, boundary func(string), automatic bool) (warnings bool) {
	for _, svc := range services {
		if err := systemctl("stop", svc); err != nil {
			if automatic {
				fmt.Printf("    WARNING: %s\n", upgradeDiagnostic("systemctl stop failed; check the affected services", err))
			} else {
				fmt.Printf("    WARNING: systemctl stop %s failed: %v\n", svc, err)
			}
			warnings = true
		}
		noteUpgradeMutation(boundary, "service_stop:"+svc)
	}
	return warnings
}

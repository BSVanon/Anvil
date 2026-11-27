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
	current       string
	target        string
	installDir    string
	healthTimeout time.Duration
}

type upgradeApplyResult struct {
	installBegan   bool
	doctorWarnings bool
}

type newBinaryCheckError struct{ err error }

func (e *newBinaryCheckError) Error() string { return e.err.Error() }
func (e *newBinaryCheckError) Unwrap() error { return e.err }

// applyVerifiedUpgrade owns every step after release verification. Its input is
// an already-verified executable, so callers can change verification mechanisms
// without duplicating the risky install/restart/rollback sequence.
func applyVerifiedUpgrade(verifiedPath string, opts upgradeApplyOptions) (upgradeApplyResult, error) {
	result := upgradeApplyResult{}
	latestClean := strings.TrimPrefix(opts.target, "v")

	step("Verifying new binary")
	out, err := exec.Command(verifiedPath, "help").CombinedOutput()
	if err != nil {
		return result, &newBinaryCheckError{err: fmt.Errorf("new binary failed to run: %v\n%s", err, string(out))}
	}
	ok("Binary verified")

	step("Checking running services")
	services := runningAnvilServices()
	if len(services) > 0 {
		fmt.Printf("    running: %s\n", strings.Join(services, ", "))
	} else {
		fmt.Println("    no anvil services running")
	}

	step("Installing binary")
	result.installBegan = true
	state, err := installUpgradeBinary(verifiedPath, opts.installDir, "/usr/local/bin/anvil")
	if err != nil {
		return result, err
	}
	destBin, backupBin, backedUp := state.destination, state.backup, state.backupAvailable
	ok("Binary installed: " + destBin)

	// Stop units first, then sweep processes systemd no longer tracks. This
	// releases LevelDB locks before migrations and restart.
	for _, svc := range services {
		_ = exec.Command("systemctl", "stop", svc).Run()
	}
	if len(services) > 0 {
		time.Sleep(time.Second)
		for _, svc := range services {
			killZombieOnPort(apiPort(strings.TrimPrefix(svc, "anvil-")))
		}
		ok("Services stopped")
	}
	if orphans, findErr := diagnostics.FindOrphans(); findErr == nil && len(orphans) > 0 {
		for _, orphan := range orphans {
			fmt.Printf("    killing orphan anvil PID %d (%s)\n", orphan.PID, truncateCmd(orphan.CmdLine, 70))
			if killErr := diagnostics.KillOrphan(orphan); killErr != nil {
				fmt.Printf("    WARNING: failed to kill orphan PID %d: %v\n", orphan.PID, killErr)
			}
		}
	}

	if added := ensureExecStartPreHook(); added > 0 {
		if reloadErr := exec.Command("systemctl", "daemon-reload").Run(); reloadErr != nil {
			fmt.Printf("    WARNING: systemctl daemon-reload failed: %v\n", reloadErr)
		}
		fmt.Printf("    added self-heal ExecStartPre hook to %d unit file(s)\n", added)
	}
	if added := ensureGatewayCapabilities(); added > 0 {
		if reloadErr := exec.Command("systemctl", "daemon-reload").Run(); reloadErr != nil {
			fmt.Printf("    WARNING: systemctl daemon-reload failed: %v\n", reloadErr)
		}
		fmt.Printf("    added gateway bind capabilities to %d unit file(s)\n", added)
	}

	migrationRan := false
	if needsV3Migrate(opts.current, latestClean) {
		step("Migrating overlay storage (v2 → v3)")
		serviceConfigs := extractServiceConfigs("/etc/systemd/system", services)
		if len(serviceConfigs) == 0 {
			fmt.Println("    no per-service config paths found in systemd unit files")
			fmt.Println("    Run manually:  sudo anvil overlay-migrate -config <path>")
		} else {
			var migrateFails []string
			migrateUser := serviceRunAsUser("/etc/systemd/system", services)
			for _, svc := range services {
				cfgPath, found := serviceConfigs[svc]
				if !found {
					continue
				}
				fmt.Printf("    %s → %s (as user %s)\n", svc, cfgPath, migrateUser)
				cmd := exec.Command("sudo", "-u", migrateUser, destBin, "overlay-migrate", "-config", cfgPath)
				migrationRan = true
				migrationOut, runErr := cmd.CombinedOutput()
				fmt.Print(string(migrationOut))
				if runErr != nil {
					migrateFails = append(migrateFails, svc)
				}
			}
			if len(migrateFails) > 0 {
				return result, fmt.Errorf("overlay-migrate failed after a data migration was started; automatic rollback is unsafe because an older binary may not read migrated data\n"+
					"manual intervention required for units: %s\n"+
					"inspect the migration output above and keep the new binary in place while repairing the affected data", strings.Join(migrateFails, ", "))
			}
			ok(fmt.Sprintf("Overlay migrated for %d node(s)", len(serviceConfigs)))
		}
	}

	if len(services) > 0 {
		endpoints, markerPaths, configFailures := serviceHealthEndpoints("/etc/systemd/system", services)
		for _, svc := range services {
			if configErr, failed := configFailures[svc]; failed {
				fmt.Printf("    WARNING: skipping health check for %s: %v\n", svc, configErr)
			}
		}
		step("Restarting services")
		fmt.Printf("    waiting up to %v for configured /status endpoints\n", opts.healthTimeout)
		plan := upgradeRestartPlan{
			services: services, endpoints: endpoints, markerPaths: markerPaths,
			destination: destBin, backup: backupBin, backupAvailable: backedUp,
			migrationRan: migrationRan, timeout: opts.healthTimeout,
		}
		if restartErr := restartServicesWithHealth(plan, productionUpgradeHealthDeps()); restartErr != nil {
			return result, restartErr
		}
		ok("Services restarted and healthy: " + strings.Join(services, ", "))
	}

	if backedUp {
		_ = os.Remove(backupBin)
	}
	step("Running post-upgrade self-heal (anvil doctor --yes)")
	doctorCmd := exec.Command(destBin, "doctor", "--yes")
	doctorCmd.Stdout = os.Stdout
	doctorCmd.Stderr = os.Stderr
	if doctorErr := doctorCmd.Run(); doctorErr != nil {
		fmt.Printf("    WARNING: post-upgrade doctor reported unresolved issues: %v\n", doctorErr)
		result.doctorWarnings = true
	}
	return result, nil
}

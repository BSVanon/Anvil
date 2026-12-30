package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/diagnostics"
)

const (
	newBinaryHelpTimeout    = 30 * time.Second
	systemctlCommandTimeout = 5 * time.Minute
	doctorCommandTimeout    = 10 * time.Minute
)

func strictRunningAnvilServices() ([]string, error) {
	states, err := enumerateUpgradeServices(true)
	if err != nil {
		return nil, err
	}
	var running []string
	for _, state := range states {
		if state.ActiveState == "active" || state.ActiveState == "activating" {
			running = append(running, state.Name)
		}
	}
	return running, nil
}

func enumerateUpgradeServices(strict bool) ([]diagnostics.ServiceState, error) {
	return systemdUpgradeServices(strict, true)
}

func systemdUpgradeServices(strict, nodesOnly bool) ([]diagnostics.ServiceState, error) {
	out, err := combinedOutputWithTimeout(systemctlCommandTimeout, "systemctl", "list-units", "--all", "--no-legend", "--plain", "anvil-*.service")
	if err != nil {
		return nil, fmt.Errorf("systemctl list-units: %w", err)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			names = append(names, strings.TrimSuffix(fields[0], ".service"))
		}
	}
	if len(names) == 0 && !strict {
		names = []string{"anvil-a", "anvil-b"}
	}
	states := make([]diagnostics.ServiceState, 0, len(names))
	for _, name := range names {
		state, fragmentPath, showErr := upgradeServiceState(name)
		if showErr != nil {
			if strict {
				return nil, fmt.Errorf("systemctl show %s.service: %w", name, showErr)
			}
			continue
		}
		if nodesOnly {
			launch, _ := classifyAnvilUnit(cliSystemdDir, name, fragmentPath)
			if launch.kind == nonNodeUnit {
				continue
			}
		}
		states = append(states, state)
	}
	return states, nil
}

func upgradeServiceState(name string) (diagnostics.ServiceState, string, error) {
	show, err := combinedOutputWithTimeout(systemctlCommandTimeout, "systemctl", "show", "--property=ActiveState,SubState,NRestarts,MainPID,FragmentPath", name+".service")
	if err != nil {
		return diagnostics.ServiceState{}, "", err
	}
	state := diagnostics.ServiceState{Name: name, ActiveState: "unknown"}
	var fragmentPath string
	for _, line := range strings.Split(string(show), "\n") {
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch key {
		case "ActiveState":
			state.ActiveState = value
		case "SubState":
			state.SubState = value
		case "NRestarts":
			state.NRestarts, _ = strconv.Atoi(value)
		case "MainPID":
			state.MainPID, _ = strconv.Atoi(value)
		case "FragmentPath":
			fragmentPath = value
		}
	}
	return state, fragmentPath, nil
}

func cleanUpgradeOrphans(orphans []diagnostics.AnvilProcess, kill func(diagnostics.AnvilProcess) error, automatic bool) {
	for _, orphan := range orphans {
		if automatic {
			fmt.Printf("    killing orphan anvil PID %d\n", orphan.PID)
		} else {
			fmt.Printf("    killing orphan anvil PID %d (%s)\n", orphan.PID, truncateCmd(orphan.CmdLine, 70))
		}
		if killErr := kill(orphan); killErr != nil {
			printUpgradeWarning(automatic, fmt.Sprintf("failed to kill orphan PID %d", orphan.PID), killErr)
		}
	}
}

func runUpgradeMigration(cmd *exec.Cmd, automatic bool, completed func()) error {
	var output []byte
	var err error
	if automatic {
		err = cmd.Run()
	} else {
		output, err = cmd.CombinedOutput()
	}
	completed()
	if !automatic {
		fmt.Print(string(output))
	} else if err != nil {
		fmt.Printf("    WARNING: overlay-migrate failed (%s)\n", upgradeProcessExitReason(err))
	}
	return err
}

func findUpgradeOrphans() ([]diagnostics.AnvilProcess, error) {
	processes, err := diagnostics.EnumerateAnvilProcesses()
	if err != nil {
		return nil, err
	}
	// A systemd-managed PID is never an orphan, even when its unit is
	// excluded from the restart plan.
	services, err := systemdUpgradeServices(false, false)
	if err != nil {
		return nil, err
	}
	tracked := make(map[int]bool)
	for _, service := range services {
		if service.MainPID > 0 {
			tracked[service.MainPID] = true
		}
	}
	var orphans []diagnostics.AnvilProcess
	for _, process := range processes {
		if !tracked[process.PID] {
			orphans = append(orphans, process)
		}
	}
	return orphans, nil
}

func automaticUpgradePreflight(systemdDir string, enumerate func() ([]string, error)) error {
	services, err := enumerate()
	if err != nil {
		return fmt.Errorf("enumerate running anvil services: %w", err)
	}
	_, _, failures := serviceHealthEndpoints(systemdDir, services)
	if len(failures) == 0 {
		return nil
	}
	var details []error
	for _, service := range services {
		if failure := failures[service]; failure != nil {
			details = append(details, fmt.Errorf("%s: %w", service, failure))
		}
	}
	return fmt.Errorf("running service health configuration is unreadable: %w", errors.Join(details...))
}

func combinedOutputWithTimeout(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func runWithTimeout(timeout time.Duration, name string, stdout, stderr *os.File, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func runSystemctl(args ...string) error {
	_, err := combinedOutputWithTimeout(systemctlCommandTimeout, "systemctl", args...)
	return err
}

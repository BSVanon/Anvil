package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"
)

type deploySetValues []string

type deployResult struct {
	failedRequiredSteps int
	unhealthyNodes      int
}

func (values *deploySetValues) String() string { return strings.Join(*values, "\n") }
func (values *deploySetValues) Set(value string) error {
	*values = append(*values, value)
	return nil
}

// cmdDeploy handles `anvil deploy` — installs or updates the Anvil mesh on this host.
//
// Pre-flight: validates config, creates dirs, ensures anvil user exists.
// Deploy: installs binary, systemd units, config files.
// Post-flight: starts services, waits for health, verifies mesh peering.
func cmdDeploy(args []string) {
	options := parseDeployOptions(args)
	if options.ownershipTimeout <= 0 {
		fatal("--ownership-timeout must be longer than zero")
	}
	deployOwnershipBudget = options.ownershipTimeout
	if options.guided {
		cmdDeployGuided(options)
		return
	}
	deployWithOptions(options)
}

func deployWithOptions(options deployOptions) (result deployResult) {
	if options.autoUpdate && options.skipHealth {
		fatal("--auto-update cannot be used with --skip-health")
	}
	nodeList, allPlans := resolveDeployOptions(options)
	plans := allPlans
	plans = pendingDeployPlans(plans, options.configDir)
	if len(plans) == 0 {
		return result
	}

	if !options.dryRun {
		deployHost.assertRoot()
		unlock, acquired, err := deployAcquireUpgradeLock(productionAutoUpdatePaths.lockPath)
		if err != nil {
			fatal("take upgrade lock: " + err.Error())
		}
		if !acquired {
			fatal("another anvil upgrade is running; deploy made no changes")
		}
		defer unlock()
	}

	fmt.Println("=== Anvil Deploy ===")
	fmt.Printf("  nodes:       %v\n", nodeList)
	if options.mode == "gateway" {
		fmt.Printf("  mode:        %s\n", options.mode)
	}
	fmt.Printf("  config-dir:  %s\n", options.configDir)
	fmt.Printf("  data-dir:    %s\n", options.dataBase)
	fmt.Printf("  install-dir: %s\n", options.installDir)
	fmt.Printf("  dry-run:     %v\n", options.dryRun)
	fmt.Println()

	// ── Pre-flight ──
	step("Pre-flight: checking environment")

	deployHost.ensureUser("anvil", options.dryRun)

	preflightDeployPlans(plans, options.configDir, options.dryRun)

	for _, plan := range plans {
		if err := installDeploySidecars(plan, options.dryRun); err != nil {
			fatal("install sidecar registry: " + err.Error())
		}
	}
	ok("Pre-flight passed")

	// ── Install binary ──
	step("Installing binary")
	selfBin, _ := os.Executable()
	destBin := filepath.Join(options.installDir, "anvil")

	if options.dryRun {
		fmt.Printf("  [dry-run] would copy %s → %s\n", selfBin, destBin)
	} else {
		if err := makeDeployDir(options.installDir, 0755); err != nil {
			fatal("create install dir: " + err.Error())
		}
		deployHost.installBinary(selfBin, destBin, nodeList)
		ok("Binary installed: " + destBin)
	}

	// ── Deploy config + systemd units ──
	for _, plan := range plans {
		step(fmt.Sprintf("Deploying Node %s", strings.ToUpper(plan.node)))
		deployResolvedPlan(plan, options.configDir, options.dryRun)
	}

	if options.dryRun {
		configureDeployAutomaticUpdates(allPlans, options.autoUpdate, true)
		fmt.Println("\n=== Dry run complete — no changes made ===")
		return result
	}

	// ── Start services ──
	step("Starting services")
	requiredStep := func(args ...string) {
		if err := deployHost.run("systemctl", args...); err != nil {
			fmt.Printf("  warning: %s %v: %v\n", "systemctl", args, err)
			result.failedRequiredSteps++
		}
	}
	for _, n := range nodeList {
		svc := serviceName(n)
		requiredStep("daemon-reload")
		requiredStep("enable", svc)
		requiredStep("start", svc)
		fmt.Printf("  started %s\n", svc)
		if n == "a" && contains(nodeList, "b") {
			time.Sleep(3 * time.Second) // let A start before B connects
		}
	}

	// ── Post-flight health check ──
	if options.skipHealth {
		configureDeployAutomaticUpdates(allPlans, options.autoUpdate, false)
		fmt.Println("\n=== Deploy complete (health check skipped) ===")
		return result
	}

	step("Post-flight health check")
	unhealthy := 0
	for _, plan := range allPlans {
		if !healthCheck(plan.statusURL, deployHealthDeadline) {
			unhealthy++
		}
	}
	result.unhealthyNodes = unhealthy

	if unhealthy > 0 {
		fmt.Println("\n⚠ Some nodes did not pass health check. Run: sudo anvil doctor -config /etc/anvil/node-a.toml")
	} else {
		ok("All nodes healthy")
	}

	if options.autoUpdate && unhealthy > 0 {
		configureDeployAutomaticUpdates(allPlans, false, false)
		fmt.Printf("deploy finished, but automatic updates were left off because %d node(s) were unhealthy; fix them, then run sudo anvil upgrade auto on\n", unhealthy)
		commandExit(1)
		return result
	}
	configureDeployAutomaticUpdates(allPlans, options.autoUpdate, false)
	fmt.Println("\n=== Deploy complete ===")
	fmt.Println("Monitor: journalctl -u anvil-a -f")
	fmt.Println("Doctor:  sudo anvil doctor -config /etc/anvil/node-a.toml")
	return result
}

// ── Pre-flight checks ──

func preflight(node, configDir, dataDir string, dryRun bool) {
	// Required subdirs for the data directory
	subdirs := []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs", "mesh"}
	for _, sub := range subdirs {
		dir := filepath.Join(dataDir, sub)
		if dryRun {
			if err := checkDeployDir(dir); os.IsNotExist(err) {
				fmt.Printf("  [dry-run] would create %s\n", dir)
			} else if err != nil {
				fatal(err.Error())
			}
			continue
		}
		if err := createPrivateDir(dataDir, dir); err != nil {
			fatal("create data dir " + dir + ": " + err.Error())
		}
		if err := deployHost.chownRecursive(dir, "anvil"); err != nil {
			fatal(err.Error())
		}
	}

	// Ensure env file exists (with WIF)
	envFile := filepath.Join(configDir, fmt.Sprintf("node-%s.env", node))
	if _, err := os.Stat(envFile); os.IsNotExist(err) {
		if dryRun {
			fmt.Printf("  [dry-run] would create %s with generated WIF\n", envFile)
		} else {
			if err := makeDeployDir(configDir, 0755); err != nil {
				fatal("create config dir: " + err.Error())
			}
			wif, pubkey := generateWIF()
			content := fmt.Sprintf("# Anvil Node %s identity — generated by anvil deploy\nANVIL_IDENTITY_WIF=%s\n", strings.ToUpper(node), wif)
			if err := writeDeployEnv(envFile, content); err != nil {
				fatal(err.Error())
			}
			ok(fmt.Sprintf("Identity generated: %s...%s", pubkey[:16], pubkey[len(pubkey)-8:]))
			fmt.Printf("  env file: %s\n", envFile)
		}
	}
}

func ensureUser(username string, dryRun bool) {
	if _, err := user.Lookup(username); err == nil {
		return
	}
	if dryRun {
		fmt.Printf("  [dry-run] would create user %s\n", username)
		return
	}
	args := []string{"--system", "--no-create-home", "--shell", "/usr/sbin/nologin", username}
	if err := run("useradd", args...); err != nil {
		fmt.Printf("  warning: %s %v: %v\n", "useradd", args, err)
	}
	fmt.Printf("  created system user: %s\n", username)
}

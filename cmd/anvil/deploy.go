package main

import (
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"
)

// cmdDeploy handles `anvil deploy` — installs or updates the Anvil mesh on this host.
//
// Pre-flight: validates config, creates dirs, ensures anvil user exists.
// Deploy: installs binary, systemd units, config files.
// Post-flight: starts services, waits for health, verifies mesh peering.
func cmdDeploy(args []string) {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	configDir := fs.String("config-dir", "/etc/anvil", "directory for node config files")
	dataBase := fs.String("data-dir", "/var/lib", "base directory for node data (creates anvil/ and anvil-b/ under this)")
	installDir := fs.String("install-dir", "/opt/anvil", "directory for the anvil binary")
	nodes := fs.String("nodes", "a", "which nodes to deploy: a, b, or ab (both)")
	seedPeer := fs.String("seed", "", "mesh seed peer URL (e.g. wss://anvil.sendbsv.com:8333)")
	nodeName := fs.String("name", "", "node display name (default: hostname)")
	publicURL := fs.String("public-url", "", "public HTTPS URL for this node (e.g. https://my-node.com)")
	mode := fs.String("mode", "standard", "node type: standard or gateway")
	apiHost := fs.String("api-host", "", "gateway api_host (gateway mode only)")
	gatewayPeersFlag := fs.String("gateway-peers", "", "comma-separated pubkey@mesh-url@overlay-url peers (gateway mode only)")
	acmeAcceptTOS := fs.Bool("acme-accept-tos", false, "accept ACME terms for a new gateway config (gateway mode only)")
	acmeEmail := fs.String("acme-email", "", "ACME account contact email for a new gateway config (gateway mode only)")
	dryRun := fs.Bool("dry-run", false, "validate and show what would happen without changing anything")
	skipHealth := fs.Bool("skip-health", false, "skip post-deploy health check")
	autoUpdate := fs.Bool("auto-update", false, "enable signed automatic updates after deployment")
	_ = fs.Parse(args)
	if *autoUpdate && *skipHealth {
		fatal("--auto-update cannot be used with --skip-health")
	}
	acmeAcceptTOSSet := false
	acmeEmailSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "acme-accept-tos":
			acmeAcceptTOSSet = true
		case "acme-email":
			acmeEmailSet = true
		}
	})

	nodeList := parseNodeList(*nodes)
	if len(nodeList) == 0 {
		fatal("--nodes must be a, b, or ab")
	}
	gatewayArgs := resolveGatewayDeployArgs(*mode, *apiHost, *gatewayPeersFlag, *acmeAcceptTOS, *acmeEmail, acmeAcceptTOSSet, acmeEmailSet)

	if !*dryRun {
		assertRoot()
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
	if *mode == "gateway" {
		fmt.Printf("  mode:        %s\n", *mode)
	}
	fmt.Printf("  config-dir:  %s\n", *configDir)
	fmt.Printf("  data-dir:    %s\n", *dataBase)
	fmt.Printf("  install-dir: %s\n", *installDir)
	fmt.Printf("  dry-run:     %v\n", *dryRun)
	fmt.Println()

	// ── Pre-flight ──
	step("Pre-flight: checking environment")

	ensureUser("anvil", *dryRun)

	for _, n := range nodeList {
		dataDir := nodeDataDir(*dataBase, n)
		preflight(n, *configDir, dataDir, *dryRun)
	}

	ok("Pre-flight passed")

	// ── Install binary ──
	step("Installing binary")
	selfBin, _ := os.Executable()
	destBin := filepath.Join(*installDir, "anvil")

	if *dryRun {
		fmt.Printf("  [dry-run] would copy %s → %s\n", selfBin, destBin)
	} else {
		if err := os.MkdirAll(*installDir, 0755); err != nil {
			fatal("create install dir: " + err.Error())
		}
		stopServices(nodeList)
		copyFile(selfBin, destBin, 0755)
		// Symlink to PATH so 'anvil' works everywhere
		_ = os.Remove("/usr/local/bin/anvil")
		_ = os.Symlink(destBin, "/usr/local/bin/anvil")
		ok("Binary installed: " + destBin)
	}

	// ── Deploy config + systemd units ──
	for _, n := range nodeList {
		dataDir := nodeDataDir(*dataBase, n)
		step(fmt.Sprintf("Deploying Node %s", strings.ToUpper(n)))
		deployAnyNode(*mode, n, *configDir, dataDir, *installDir, *seedPeer, *nodeName, *publicURL, *apiHost, gatewayArgs, *dryRun)
	}

	if *dryRun {
		enableDeployAutoUpdate(*autoUpdate, true)
		fmt.Println("\n=== Dry run complete — no changes made ===")
		return
	}

	// ── Start services ──
	step("Starting services")
	for _, n := range nodeList {
		svc := serviceName(n)
		run("systemctl", "daemon-reload")
		run("systemctl", "enable", svc)
		run("systemctl", "start", svc)
		fmt.Printf("  started %s\n", svc)
		if n == "a" && contains(nodeList, "b") {
			time.Sleep(3 * time.Second) // let A start before B connects
		}
	}

	// ── Post-flight health check ──
	if *skipHealth {
		enableDeployAutoUpdate(*autoUpdate, false)
		fmt.Println("\n=== Deploy complete (health check skipped) ===")
		return
	}

	step("Post-flight health check")
	time.Sleep(5 * time.Second) // allow header sync to start
	unhealthy := 0
	for _, n := range nodeList {
		port := apiPort(n)
		if !healthCheck(port) {
			unhealthy++
		}
	}

	if unhealthy > 0 {
		fmt.Println("\n⚠ Some nodes did not pass health check. Run: anvil doctor -config /etc/anvil/node-a.toml")
	} else {
		ok("All nodes healthy")
	}

	if *autoUpdate && unhealthy > 0 {
		fmt.Printf("deploy finished, but automatic updates were left off because %d node(s) were unhealthy; fix them, then run sudo anvil upgrade auto on\n", unhealthy)
		os.Exit(1)
	}
	enableDeployAutoUpdate(*autoUpdate, false)
	fmt.Println("\n=== Deploy complete ===")
	fmt.Println("Monitor: journalctl -u anvil-a -f")
	fmt.Println("Doctor:  anvil doctor -config /etc/anvil/node-a.toml")
}

// ── Pre-flight checks ──

func preflight(node, configDir, dataDir string, dryRun bool) {
	// Required subdirs for the data directory
	subdirs := []string{"headers", "envelopes", "overlay", "wallet", "invoices", "proofs", "mesh"}
	for _, sub := range subdirs {
		dir := filepath.Join(dataDir, sub)
		if dryRun {
			if _, err := os.Stat(dir); os.IsNotExist(err) {
				fmt.Printf("  [dry-run] would create %s\n", dir)
			}
			continue
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			fatal("create data dir " + dir + ": " + err.Error())
		}
		chownRecursive(dir, "anvil")
	}

	// Ensure env file exists (with WIF)
	envFile := filepath.Join(configDir, fmt.Sprintf("node-%s.env", node))
	if _, err := os.Stat(envFile); os.IsNotExist(err) {
		if dryRun {
			fmt.Printf("  [dry-run] would create %s with generated WIF\n", envFile)
		} else {
			if err := os.MkdirAll(configDir, 0755); err != nil {
				fatal("create config dir: " + err.Error())
			}
			wif, pubkey := generateWIF()
			content := fmt.Sprintf("# Anvil Node %s identity — generated by anvil deploy\nANVIL_IDENTITY_WIF=%s\n", strings.ToUpper(node), wif)
			if err := os.WriteFile(envFile, []byte(content), 0600); err != nil {
				fatal("write env file: " + err.Error())
			}
			chown(envFile, "anvil")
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
	run("useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", username)
	fmt.Printf("  created system user: %s\n", username)
}

// ── Deploy a single node ──

func deployNode(node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL string, dryRun bool) {
	// Systemd unit
	unitContent := renderUnit(node, configDir, dataDir, installDir)
	unitPath := fmt.Sprintf("/etc/systemd/system/%s.service", serviceName(node))
	if dryRun {
		fmt.Printf("  [dry-run] would write %s\n", unitPath)
	} else {
		if err := os.WriteFile(unitPath, []byte(unitContent), 0644); err != nil {
			fatal("write systemd unit: " + err.Error())
		}
		fmt.Printf("  wrote %s\n", unitPath)
	}

	// Config file (only if not already present — never overwrite existing config)
	tomlPath := filepath.Join(configDir, fmt.Sprintf("node-%s.toml", node))
	if _, err := os.Stat(tomlPath); os.IsNotExist(err) {
		tomlContent := renderConfig(node, dataDir, seedPeer, nodeName, publicURL, configDir)
		if dryRun {
			fmt.Printf("  [dry-run] would write %s\n", tomlPath)
		} else {
			if err := os.WriteFile(tomlPath, []byte(tomlContent), 0644); err != nil {
				fatal("write config file: " + err.Error())
			}
			fmt.Printf("  wrote %s\n", tomlPath)
		}
	} else {
		fmt.Printf("  %s exists — not overwriting\n", tomlPath)
	}

	chownRecursive(dataDir, "anvil")
}

// ── Templates ──

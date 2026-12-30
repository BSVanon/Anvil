package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

const (
	githubRepo = "BSVanon/Anvil"
	githubAPI  = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
	githubDL   = "https://github.com/" + githubRepo + "/releases/download"
)

// cmdUpgrade handles both manual upgrades and the opt-in automatic updater.
// Automatic routing precedes manual flag parsing so it has an independent CLI.
func cmdUpgrade(args []string) {
	if len(args) > 0 && args[0] == "auto" {
		if err := configureNetworkForCLI(""); err != nil {
			if len(args) > 1 && args[1] == "run" {
				fatal(upgradeDiagnostic("network setup failed; check the node configuration referenced by systemd and net.proxy / net.proxy_mode", err))
			} else {
				fatal("net settings: " + err.Error())
			}
			return
		}
		cmdUpgradeAuto(args[1:])
		return
	}

	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	installDir := fs.String("install-dir", "/opt/anvil", "directory containing the anvil binary")
	version := fs.String("version", "latest", "version to install (e.g. v0.5.0, or 'latest')")
	configPath := fs.String("config", "", "node TOML whose upgrade discovery settings are used")
	check := fs.Bool("check", false, "check for updates without installing")
	force := fs.Bool("force", false, "install even if already on the latest version")
	allowUnsigned := fs.Bool("allow-unsigned", false, "bypass release signature verification (unsafe)")
	fromChain := fs.String("from-chain", "", "install the release identified by an on-chain manifest txid")
	healthTimeout := fs.Duration("health-timeout", 300*time.Second, "maximum time to wait for restarted service APIs")
	_ = fs.Parse(args)
	if *healthTimeout <= 0 {
		fatal("--health-timeout must be greater than zero")
	}
	if err := configureNetworkForCLI(*configPath); err != nil {
		fatal("net settings: " + err.Error())
	}
	if *fromChain != "" {
		if flagWasSet(fs, "version") || flagWasSet(fs, "allow-unsigned") {
			fatal("--from-chain cannot be combined with --version or --allow-unsigned")
		}
		if err := upgradeFromChain(*fromChain, chainUpgradeOptions{installDir: *installDir, check: *check, force: *force, healthTimeout: *healthTimeout}); err != nil {
			fatal(err.Error())
		}
		return
	}
	var startIdentity binaryIdentity
	if !*check {
		var err error
		startIdentity, err = installedBinaryIdentity(filepath.Join(*installDir, "anvil"))
		if err != nil {
			fatal("inspect installed binary: " + err.Error())
		}
	}

	current := anvilversion.Version
	var target releaseTarget
	if *version == "latest" {
		discovered, err := resolveLatestManualRelease(*configPath, current)
		if err != nil {
			if discovered.Source == "chain" {
				printChainDiscovery(discovered.Discovery)
			}
			fatal(err.Error())
		}
		target = discovered.Target
		if discovered.Source == "chain" {
			if *allowUnsigned {
				fatal("--allow-unsigned cannot be used with chain discovery")
			}
			printChainDiscovery(discovered.Discovery)
			if err := upgradeFromChainWithDeps(target.manifestTxid, chainUpgradeOptions{installDir: *installDir, check: *check, force: *force, healthTimeout: *healthTimeout}, target.chainVerifyDeps); err != nil {
				fatal(err.Error())
			}
			return
		}
		fmt.Println("  discovery source: hosted")
	} else {
		target = resolveRelease(*version)
	}
	latest := target.tag
	if *check {
		printVersionCheck(current, latest)
		printReleaseSignatureCheck(target)
		return
	}

	if !upgradeVersionAllowed(current, latest, *force) {
		return
	}
	if !versionNewerOrEqual(latest, current) {
		warnDowngradeOverlay(os.Stdout, productionAutoUpdateDeps(), latest)
	}

	assertRoot()
	unlock, acquired, err := acquireUpgradeLock(productionAutoUpdatePaths.lockPath)
	if err != nil {
		fatal("take upgrade lock: " + err.Error())
	}
	if !acquired {
		fatal("another anvil upgrade is running; try again when it finishes")
	}
	defer unlock()
	lockedIdentity, err := installedBinaryIdentity(filepath.Join(*installDir, "anvil"))
	if err != nil {
		fatal("inspect installed binary after taking upgrade lock: " + err.Error())
	}
	if !startIdentity.equal(lockedIdentity) {
		fatal("the installed binary changed while this command was starting; run it again")
	}

	fmt.Println("=== Anvil Upgrade ===")
	fmt.Printf("  current:  %s\n", current)
	fmt.Printf("  target:   %s\n\n", latest)
	step("Downloading and verifying release")
	var applied upgradeApplyResult
	_, err = verifyReleaseThen(target, "", *allowUnsigned, productionUpgradeArtifactDeps(), func(verified verifiedRelease) error {
		ok(fmt.Sprintf("Downloaded %s (%.1f MB)", latest, float64(verified.size)/(1024*1024)))
		if verified.signatureWasValid {
			ok("Release signature verified: " + publicKeyHex(verified.signer))
		} else {
			fmt.Printf("\n    WARNING: UNSIGNED RELEASE OVERRIDE FOR %s\n", latest)
			fmt.Printf("    Signature verification failed: %v\n", releaseVerificationError(verified.signer, verified.unsignedReason))
			fmt.Println("    Continuing only because --allow-unsigned was explicitly supplied.")
		}
		ok("SHA256 verified: " + verified.sha256[:16] + "...")
		return applyVerifiedUpgrade(verified.tempPath, upgradeApplyOptions{
			current: current, target: latest, installDir: *installDir, healthTimeout: *healthTimeout,
			result: &applied,
		})
	})
	if err != nil {
		fatal(err.Error())
	}

	fmt.Println()
	if !applied.doctorWarnings && !applied.warnings {
		fmt.Printf("  Upgrade complete: %s → %s\n", current, latest)
	} else {
		fmt.Printf("  Upgrade partial: binary is %s but some issues need manual follow-up (see the warnings above)\n", latest)
	}
	fmt.Println()
}

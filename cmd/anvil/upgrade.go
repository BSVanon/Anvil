package main

import (
	"flag"
	"fmt"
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
		cmdUpgradeAuto(args[1:])
		return
	}

	fs := flag.NewFlagSet("upgrade", flag.ExitOnError)
	installDir := fs.String("install-dir", "/opt/anvil", "directory containing the anvil binary")
	version := fs.String("version", "latest", "version to install (e.g. v0.5.0, or 'latest')")
	check := fs.Bool("check", false, "check for updates without installing")
	force := fs.Bool("force", false, "install even if already on the latest version")
	allowUnsigned := fs.Bool("allow-unsigned", false, "bypass release signature verification (unsafe)")
	fromChain := fs.String("from-chain", "", "install the release identified by an on-chain manifest txid")
	healthTimeout := fs.Duration("health-timeout", 300*time.Second, "maximum time to wait for restarted service APIs")
	_ = fs.Parse(args)
	if *healthTimeout <= 0 {
		fatal("--health-timeout must be greater than zero")
	}
	if *fromChain != "" {
		if flagWasSet(args, "version") || flagWasSet(args, "allow-unsigned") {
			fatal("--from-chain cannot be combined with --version or --allow-unsigned")
		}
		if err := upgradeFromChain(*fromChain, chainUpgradeOptions{installDir: *installDir, check: *check, force: *force, healthTimeout: *healthTimeout}); err != nil {
			fatal(err.Error())
		}
		return
	}

	current := anvilversion.Version
	target := resolveRelease(*version)
	latest := target.tag
	if *check {
		printVersionCheck(current, latest)
		printReleaseSignatureCheck(target)
		return
	}

	if !upgradeVersionAllowed(current, latest, *force) {
		return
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
		var applyErr error
		applied, applyErr = applyVerifiedUpgrade(verified.tempPath, upgradeApplyOptions{
			current: current, target: latest, installDir: *installDir, healthTimeout: *healthTimeout,
		})
		return applyErr
	})
	if err != nil {
		fatal(err.Error())
	}

	fmt.Println()
	if !applied.doctorWarnings {
		fmt.Printf("  Upgrade complete: %s → %s\n", current, latest)
	} else {
		fmt.Printf("  Upgrade partial: binary is %s but some issues need manual follow-up (see doctor output above)\n", latest)
	}
	fmt.Println()
}

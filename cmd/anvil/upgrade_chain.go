package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/releasechain"
	"github.com/BSVanon/Anvil/internal/txsource"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
)

type chainUpgradeOptions struct {
	installDir    string
	check         bool
	force         bool
	healthTimeout time.Duration
}

type chainUpgradeDeps struct {
	chainVerifyDeps
	current       string
	binaryName    func() string
	beforeInstall func()
	identity      func(string) (binaryIdentity, error)
	lock          func(string) (func(), bool, error)
	chmod         func(string, os.FileMode) error
	apply         func(string, upgradeApplyOptions) error
}

func upgradeVersionAllowed(current, target string, force bool) bool {
	latestClean := strings.TrimPrefix(target, "v")
	if !versionNewerOrEqual(current, latestClean) || force {
		return true
	}
	if current == latestClean {
		fmt.Printf("  Already on %s (latest). Use --force to reinstall.\n", current)
	} else {
		fmt.Printf("  Current %s is ahead of release %s. Use --force to downgrade.\n", current, target)
	}
	return false
}

func upgradeFromChain(txid string, opts chainUpgradeOptions) error {
	if !txsource.ValidTxid(txid) {
		return errors.New("manifest txid must be 64 lowercase hex characters")
	}
	verifyDeps, err := productionChainVerifyDeps()
	if err != nil {
		return err
	}
	return upgradeFromChainWithDeps(txid, opts, verifyDeps)
}

func upgradeFromChainWithDeps(txid string, opts chainUpgradeOptions, verifyDeps chainVerifyDeps) error {
	if !txsource.ValidTxid(txid) {
		return errors.New("manifest txid must be 64 lowercase hex characters")
	}
	ctx, cancel := context.WithTimeout(context.Background(), binaryRequestLimit)
	defer cancel()
	return runUpgradeFromChain(ctx, txid, opts, chainUpgradeDeps{chainVerifyDeps: verifyDeps, current: anvilversion.Version, binaryName: binaryName, beforeInstall: assertRoot, identity: installedBinaryIdentity, lock: acquireUpgradeLock, chmod: os.Chmod, apply: applyVerifiedUpgrade})
}

func runUpgradeFromChain(ctx context.Context, txid string, opts chainUpgradeOptions, deps chainUpgradeDeps) error {
	if deps.binaryName == nil || deps.identity == nil || deps.lock == nil || deps.chmod == nil || deps.apply == nil {
		return errors.New("chain upgrade dependencies are incomplete")
	}
	// As on the GitHub path, the installed binary is noted before anything is
	// fetched and compared again under the lock, so a process started from a
	// binary that another upgrade has since replaced stops.
	installedPath := filepath.Join(opts.installDir, "anvil")
	var startIdentity binaryIdentity
	if !opts.check {
		var err error
		if startIdentity, err = deps.identity(installedPath); err != nil {
			return fmt.Errorf("inspect installed binary: %w", err)
		}
	}
	manifest, signer, err := fetchVerifiedManifest(ctx, txid, deps.chainVerifyDeps)
	if err != nil {
		return err
	}
	name := deps.binaryName()
	selected, err := selectManifestBinary(manifest, name)
	if err != nil {
		return err
	}
	// The manifest's signature already vouches for its tag, so an install
	// settles the version, root and lock, as the GitHub path does, before it
	// downloads any part.
	current := deps.current
	if !opts.check {
		if !upgradeVersionAllowed(current, manifest.Tag, opts.force) {
			return nil
		}
		if deps.beforeInstall != nil {
			deps.beforeInstall()
		}
		unlock, acquired, err := deps.lock(productionAutoUpdatePaths.lockPath)
		if err != nil {
			return fmt.Errorf("take upgrade lock: %w", err)
		}
		if !acquired {
			return errors.New("another anvil upgrade is running; try again when it finishes")
		}
		defer unlock()
		lockedIdentity, err := deps.identity(installedPath)
		if err != nil {
			return fmt.Errorf("inspect installed binary after taking upgrade lock: %w", err)
		}
		if !startIdentity.equal(lockedIdentity) {
			return errors.New("the installed binary changed while this command was starting; run it again")
		}
	}
	verified, err := releasechain.VerifyBinaryParts(ctx, deps.fetcher, *selected, "")
	if err != nil {
		return err
	}
	defer verified.Cleanup()
	fmt.Printf("  tag: %s\n  signer: %s\n  binary: %s (%d bytes, %s)\n", manifest.Tag, publicKeyHex(signer), selected.Name, verified.Size, verified.SHA256)
	if opts.check {
		return nil
	}
	if err := deps.chmod(verified.Path, 0755); err != nil {
		return fmt.Errorf("make verified binary executable: %w", err)
	}
	fmt.Println("=== Anvil Upgrade (on chain) ===")
	var applied upgradeApplyResult
	if err := deps.apply(verified.Path, upgradeApplyOptions{current: current, target: manifest.Tag, installDir: opts.installDir, healthTimeout: opts.healthTimeout, result: &applied}); err != nil {
		return err
	}
	if !applied.doctorWarnings && !applied.warnings {
		fmt.Printf("\n  Upgrade complete: %s → %s\n\n", current, manifest.Tag)
	} else {
		fmt.Printf("\n  Upgrade partial: binary is %s but some issues need manual follow-up\n\n", manifest.Tag)
	}
	return nil
}

func selectManifestBinary(manifest *releasechain.Manifest, name string) (*releasechain.ManifestBinary, error) {
	if manifest != nil {
		for index := range manifest.Binaries {
			if manifest.Binaries[index].Name == name {
				return &manifest.Binaries[index], nil
			}
		}
	}
	return nil, fmt.Errorf("manifest has no binary for this platform (%s)", name)
}

// installAutomaticChainRelease uses the same manifest, signature, part and
// checksum verifier as --from-chain, then joins the existing automatic
// install boundary only after all bytes have verified.
func installAutomaticChainRelease(target releaseTarget, beforeApply func() error, commitInstall func(func() error) error, boundary func(string)) (upgradeApplyResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), binaryRequestLimit)
	defer cancel()
	manifest, signer, err := fetchVerifiedManifest(ctx, target.manifestTxid, target.chainVerifyDeps)
	if err != nil {
		return upgradeApplyResult{}, err
	}
	selected, err := selectManifestBinary(manifest, target.binaryName)
	if err != nil {
		return upgradeApplyResult{}, err
	}
	verified, err := releasechain.VerifyBinaryParts(ctx, target.chainVerifyDeps.fetcher, *selected, "")
	if err != nil {
		return upgradeApplyResult{}, err
	}
	defer verified.Cleanup()
	if err := os.Chmod(verified.Path, 0755); err != nil {
		return upgradeApplyResult{}, fmt.Errorf("make verified binary executable: %w", err)
	}
	fmt.Printf("  tag: %s\n  signer: %s\n  binary: %s (%d bytes, %s)\n", manifest.Tag, publicKeyHex(signer), selected.Name, verified.Size, verified.SHA256)
	var applied upgradeApplyResult
	err = applyVerifiedUpgrade(verified.Path, upgradeApplyOptions{
		current: anvilversion.Version, target: manifest.Tag, installDir: "/opt/anvil", healthTimeout: 300 * time.Second,
		automatic: true, systemdDir: "/etc/systemd/system", runningServices: strictRunningAnvilServices,
		result: &applied, beforeInstall: beforeApply, commitInstall: commitInstall, mutationBoundary: boundary,
	})
	return applied, err
}

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func prepareDeploySidecars(source string, plans []deployPlan, configDir string) error {
	data, err := readSidecarInput(source)
	if err != nil {
		return err
	}
	for i := range plans {
		plan := &plans[i]
		if deployPlanInstalled(*plan, configDir) {
			continue
		}
		catalog := sidecar.BindingCatalog{LookupServices: make(map[string]bool), AdmissionTopics: make(map[string]bool)}
		if plan.overlayEnabled {
			loaded, _ := declared.LoadDir(filepath.Join(plan.dataDir, "topics"), v3engine.ReservedTopicNames())
			for _, item := range loaded {
				catalog.LookupServices[item.Decl.Service] = true
				catalog.AdmissionTopics[item.Decl.Manager] = true
			}
		}
		plan.sidecars, err = sidecar.NormalizeRegistry(data, catalog)
		if err != nil {
			var binding *sidecar.BindingError
			if errors.As(err, &binding) {
				return errors.New(binding.OperatorReason())
			}
			return errors.New("invalid sidecar registry JSON, entries, or normalized size")
		}
		if _, err := sidecar.MatchInstalledRegistry(filepath.Join(plan.dataDir, "sidecars.json"), plan.sidecars); err != nil {
			return fmt.Errorf("node %s already has a different registry or its path is unavailable", plan.node)
		}
	}
	return nil
}

func installDeploySidecars(plan deployPlan, dryRun bool) error {
	if plan.sidecars == nil {
		return nil
	}
	dest := filepath.Join(plan.dataDir, "sidecars.json")
	installed, err := sidecar.MatchInstalledRegistry(dest, plan.sidecars)
	if err != nil {
		return err
	}
	if installed {
		if dryRun {
			return nil
		}
		return fsutil.SyncDir(plan.dataDir)
	}
	if dryRun {
		fmt.Printf("  [dry-run] would write %s (0600, anvil owner)\n", dest)
		return nil
	}
	f, err := os.CreateTemp(plan.dataDir, "sidecars-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	_, writeErr := f.Write(plan.sidecars)
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := deployHost.chownRecursive(f.Name(), "anvil"); err != nil {
		return err
	}
	// Link the complete, daemon-owned file without overwriting a registry
	// created after preflight.
	if err := os.Link(f.Name(), dest); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if installed, _ := sidecar.MatchInstalledRegistry(dest, plan.sidecars); !installed {
			return err
		}
	}
	return fsutil.SyncDir(plan.dataDir)
}

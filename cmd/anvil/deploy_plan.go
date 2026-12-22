package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/storage"
)

type deployPlan struct {
	node           string
	dataDir        string
	unitPath       string
	unitContent    string
	configContent  string
	statusURL      string
	gateway        bool
	sidecars       []byte
	overlayEnabled bool
	storageOpts    storage.Options // the effective storage settings, for the cross-node cap check
}

func resolveDeployPlan(mode, node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL, apiHost string, args gatewayDeployArgs, assignments []string) (deployPlan, error) {
	gateway := mode == "gateway"
	var rendered string
	if gateway {
		rendered = renderGatewayConfig(node, dataDir, configDir, apiHost, nodeName, args)
	} else {
		rendered = renderConfig(node, dataDir, seedPeer, nodeName, publicURL, configDir)
	}
	rendered, err := applyDeployAssignments(rendered, assignments)
	if err != nil {
		return deployPlan{}, err
	}
	effective, err := config.Parse([]byte(rendered))
	if err != nil {
		return deployPlan{}, fmt.Errorf("rendered config is invalid: %w", err)
	}
	if err := storage.CheckPublicURL(effective); err != nil {
		return deployPlan{}, err
	}
	if err := storage.CheckCap(storage.OptionsFromConfig(effective)); err != nil {
		return deployPlan{}, err
	}
	statusURL, err := statusURLForListen(effective.Node.APIListen)
	if err != nil {
		return deployPlan{}, fmt.Errorf("rendered node.api_listen is invalid: %w", err)
	}

	var unit string
	if gateway {
		unit, err = renderGatewayUnit(node, configDir, effective.Node.DataDir, installDir)
	} else {
		unit = renderUnit(node, configDir, effective.Node.DataDir, installDir)
	}
	if err != nil {
		return deployPlan{}, err
	}
	unitPath := deployHost.unitPath(serviceName(node))
	return deployPlan{node: node, dataDir: effective.Node.DataDir, unitPath: unitPath, unitContent: unit, configContent: rendered, statusURL: statusURL, gateway: gateway, overlayEnabled: effective.Overlay.Enabled, storageOpts: storage.OptionsFromConfig(effective)}, nil
}

func preflightDeployPlans(plans []deployPlan, configDir string, dryRun bool) {
	for _, plan := range plans {
		if deployPlanInstalled(plan, configDir) {
			continue
		}
		preflight(plan.node, configDir, plan.dataDir, dryRun)
	}
}

func pendingDeployPlans(plans []deployPlan, configDir string) []deployPlan {
	pending := make([]deployPlan, 0, len(plans))
	for _, plan := range plans {
		if deployPlanInstalled(plan, configDir) {
			path := filepath.Join(configDir, fmt.Sprintf("node-%s.toml", plan.node))
			fmt.Printf("  %s already installed; use `sudo anvil config set`\n", path)
			continue
		}
		pending = append(pending, plan)
	}
	return pending
}

func deployResolvedPlan(plan deployPlan, configDir string, dryRun bool) {
	tomlPath := filepath.Join(configDir, fmt.Sprintf("node-%s.toml", plan.node))
	if deployPlanInstalled(plan, configDir) {
		fmt.Printf("  %s already installed; use `sudo anvil config set`\n", tomlPath)
		return
	}
	if dryRun {
		fmt.Printf("  [dry-run] would write %s\n", plan.unitPath)
	} else if err := writeDeployFile(plan.unitPath, plan.unitContent, 0644); err != nil {
		fatal("write systemd unit: " + err.Error())
	} else {
		fmt.Printf("  wrote %s\n", plan.unitPath)
	}

	suffix := ""
	if plan.gateway {
		suffix = " (gateway)"
	}
	if dryRun {
		fmt.Printf("  [dry-run] would write %s%s\n", tomlPath, suffix)
	} else if err := writeDeployFile(tomlPath, plan.configContent, 0644); err != nil {
		fatal("write config file: " + err.Error())
	} else {
		fmt.Printf("  wrote %s%s\n", tomlPath, suffix)
	}
	if dryRun {
		return
	}
	if err := deployHost.chownRecursive(plan.dataDir, "anvil"); err != nil {
		fatal(err.Error())
	}
}

func deployPlanInstalled(plan deployPlan, configDir string) bool {
	_, err := os.Stat(filepath.Join(configDir, fmt.Sprintf("node-%s.toml", plan.node)))
	return !os.IsNotExist(err)
}

func writeDeployFile(path, content string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	created := err == nil
	if os.IsExist(err) {
		// An existing name keeps its mode. O_CREATE still creates the target of a
		// dangling symlink, as os.WriteFile did before.
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	}
	if err != nil {
		return err
	}
	return writeOpenedDeployFile(f, content, mode, created)
}

func writeOpenedDeployFile(f *os.File, content string, mode os.FileMode, created bool) error {
	_, err := io.WriteString(f, content)
	if err == nil && created {
		err = f.Chmod(mode)
	}
	return errors.Join(err, f.Close())
}

func writeDeployEnv(path, content string) error {
	const mode = 0600
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create env file %s", path)
	}
	if err := writeOpenedDeployFile(f, content, mode, true); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write env file %s", path)
	}
	if err := deployHost.chown(path, "anvil"); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("set env file ownership: %s", path)
	}
	return nil
}

func deployNode(node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL string, dryRun bool) {
	deployNodeWithSettings(node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL, nil, dryRun)
}

func deployNodeWithSettings(node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL string, assignments []string, dryRun bool) {
	deployAnyNodeWithSettings("standard", node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL, "", gatewayDeployArgs{}, assignments, dryRun)
}

func deployAnyNodeWithSettings(mode, node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL, apiHost string, args gatewayDeployArgs, assignments []string, dryRun bool) {
	plan, err := resolveDeployPlan(mode, node, configDir, dataDir, installDir, seedPeer, nodeName, publicURL, apiHost, args, assignments)
	if err != nil {
		fatal("--set: " + err.Error())
	}
	deployResolvedPlan(plan, configDir, dryRun)
}

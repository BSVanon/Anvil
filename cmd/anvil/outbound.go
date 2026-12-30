package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// configureNetwork sets netguard's process-wide Network from cfg's [net]
// settings. Every entry point that dials calls it once, right after it
// loads its config and before any dial (netguard.Configure refuses a
// change after the first dial). A command that never dials, or that only
// dials this node's own loopback port, does not need it.
func configureNetwork(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	if cfg.Net.ProxyUnusable {
		// An ignored settings overlay asked for proxying with a proxy that
		// cannot be used: refuse what needs the proxy; never dial direct.
		return netguard.ConfigureUnusableProxy(cfg.Net.ProxyMode)
	}
	return netguard.Configure(cfg.Net.Proxy, cfg.Net.ProxyMode)
}

// mustConfigureNetwork is configureNetwork for a command that cannot go on
// with the wrong network settings: it prints the error and exits.
func mustConfigureNetwork(cfg *config.Config) {
	if err := configureNetwork(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "network setup failed. Check net.proxy and net.proxy_mode (%s)\n", netguard.ErrorClass(err))
		os.Exit(1)
	}
}

// configureNetworkForCLI applies an explicit node config, or discovers every
// installed node unit and applies the strictest proxy mode among their configs.
// With no installed config it uses the compiled defaults.
func configureNetworkForCLI(configPath string) error {
	return configureNetworkForCLIIn(configPath, cliSystemdDir)
}

var cliSystemdDir = "/etc/systemd/system"

func configureNetworkForCLIIn(configPath, systemdDir string) error {
	return configureNetworkForCLIInWithLoader(configPath, systemdDir, config.LoadStrictOverlay)
}

func configureNetworkForCLIInWithLoader(configPath, systemdDir string, loadConfig func(string) (*config.Config, error)) error {
	if configPath != "" {
		cfg, err := loadConfig(configPath)
		if err != nil {
			return fmt.Errorf("node config %s: %w; run with sudo or pass --config", configPath, err)
		}
		printCLIConfigWarnings(cfg)
		return configureNetwork(cfg)
	}
	entries, err := os.ReadDir(systemdDir)
	if err != nil {
		if os.IsNotExist(err) {
			cfg, parseErr := config.Parse(nil)
			if parseErr != nil {
				return parseErr
			}
			return configureNetwork(cfg)
		}
		return fmt.Errorf("discover node configs: %w; pass --config", err)
	}
	var services []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, "anvil-") && strings.HasSuffix(name, ".service") {
			services = append(services, strings.TrimSuffix(name, ".service"))
		}
	}
	paths, err := strictServiceConfigs(systemdDir, services)
	if err != nil {
		return err
	}
	var strictest *config.Config
	strictestRank := -1
	for _, unit := range services {
		path, ok := paths[unit]
		if !ok {
			continue
		}
		cfg, loadErr := loadConfig(path)
		if loadErr != nil {
			return fmt.Errorf("%s.service: node config %s cannot be read; run with sudo or pass --config: %w", unit, path, loadErr)
		}
		printCLIConfigWarnings(cfg)
		rank := map[string]int{"off": 0, "onion": 1, "all": 2}[cfg.Net.ProxyMode]
		if rank > strictestRank {
			strictest, strictestRank = cfg, rank
		}
	}
	if strictest == nil {
		strictest, err = config.Parse(nil)
		if err != nil {
			return err
		}
	}
	return configureNetwork(strictest)
}

func printCLIConfigWarnings(cfg *config.Config) {
	for _, warning := range cfg.Warnings {
		fmt.Fprintln(os.Stderr, "warning: "+warning)
	}
}

// strictServiceConfigs extracts each installed node unit's config. CLI
// commands cannot safely assume compiled defaults when a unit is unreadable
// or has an unfamiliar command line: its effective network settings are then
// unknown.
func strictServiceConfigs(systemdDir string, services []string) (map[string]string, error) {
	paths := make(map[string]string, len(services))
	for _, unit := range services {
		launch, err := classifyAnvilUnit(systemdDir, unit, filepath.Join(systemdDir, unit+".service"))
		if err != nil {
			return nil, fmt.Errorf("%s.service: unit file cannot be read; pass --config: %w", unit, err)
		}
		if launch.kind == nonNodeUnit {
			continue
		}
		if launch.kind == unknownUnit {
			return nil, fmt.Errorf("%s.service: config path cannot be determined; pass --config", unit)
		}
		path, ok := nodeConfigPath([]execCommand{launch.command})
		if !ok {
			return nil, fmt.Errorf("%s.service: config path cannot be determined; pass --config", unit)
		}
		paths[unit] = path
	}
	return paths, nil
}

// trustedHTTP returns a client for an endpoint the operator configured (a
// broadcaster, the release source, a provider). It dials through netguard,
// so net.proxy_mode applies. timeout bounds the whole request; zero is
// none beyond netguard's dial and header timeouts.
func trustedHTTP(timeout time.Duration) *http.Client {
	return netguard.TrustedClient(netguard.TimeoutOptions(timeout))
}

// loopbackHTTP returns a client that reaches this host's loopback addresses
// only: for the admin CLIs and probes that call the node's own port. That
// traffic never leaves the machine, so net.proxy never carries it.
func loopbackHTTP(timeout time.Duration) *http.Client {
	return netguard.LoopbackClient(netguard.TimeoutOptions(timeout))
}

// probeHTTP returns the loopback client when rawURL is on this host and the
// trusted client otherwise, for a probe whose target comes from the config.
func probeHTTP(rawURL string, timeout time.Duration) *http.Client {
	return netguard.ClientForURL(rawURL, netguard.TimeoutOptions(timeout))
}

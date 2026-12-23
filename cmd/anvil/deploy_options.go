package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
)

type deployOptions struct {
	guided, dryRun, skipHealth, autoUpdate bool
	configDir, dataBase, installDir        string
	nodes, seedPeer, nodeName, publicURL   string
	mode, apiHost, apiIPs, gatewayPeers    string
	apiIPReader                            gatewayIPReader
	apiIPsSet                              bool
	acmeAcceptTOS                          bool
	acmeEmail                              string
	acmeAcceptTOSSet, acmeEmailSet         bool
	setAssignments                         []string
	sidecarFile                            string
	ownershipTimeout                       time.Duration
}

func parseDeployOptions(args []string) deployOptions {
	if name := repeatedDeployFlag(args); name != "" {
		fatal(fmt.Sprintf("--%s may be specified only once", name))
	}
	var options deployOptions
	var setFlags deploySetValues
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	fs.BoolVar(&options.guided, "guided", false, "run the guided first-install flow")
	fs.StringVar(&options.configDir, "config-dir", "/etc/anvil", "directory for node config files")
	fs.StringVar(&options.dataBase, "data-dir", "/var/lib", "base directory for node data (creates anvil/ and anvil-b/ under this)")
	fs.StringVar(&options.installDir, "install-dir", "/opt/anvil", "directory for the anvil binary")
	fs.StringVar(&options.nodes, "nodes", "a", "which nodes to deploy: a, b, or ab (both)")
	fs.StringVar(&options.seedPeer, "seed", "", "mesh seed peer URL")
	fs.StringVar(&options.nodeName, "name", "", "node display name (default: hostname)")
	fs.StringVar(&options.publicURL, "public-url", "", "public HTTPS URL for this node (e.g. https://my-node.com)")
	fs.StringVar(&options.mode, "mode", "standard", "node type: standard or gateway")
	fs.StringVar(&options.apiHost, "api-host", "", "gateway api_host (gateway mode only)")
	fs.StringVar(&options.apiIPs, "api-ips", os.Getenv("ANVIL_API_IPS"), "comma-separated public IPs or auto (gateway mode only)")
	fs.StringVar(&options.gatewayPeers, "gateway-peers", "", "comma-separated pubkey@mesh-url@overlay-url peers (gateway mode only)")
	fs.BoolVar(&options.acmeAcceptTOS, "acme-accept-tos", false, "accept ACME terms for a new gateway config (gateway mode only)")
	fs.StringVar(&options.acmeEmail, "acme-email", "", "ACME account contact email for a new gateway config (gateway mode only)")
	fs.BoolVar(&options.dryRun, "dry-run", false, "validate and show what would happen without changing anything")
	fs.BoolVar(&options.skipHealth, "skip-health", false, "skip post-deploy health check")
	fs.BoolVar(&options.autoUpdate, "auto-update", false, "enable signed automatic updates after deployment")
	fs.StringVar(&options.sidecarFile, "sidecars", "", "install a side-car registry JSON file")
	fs.DurationVar(&options.ownershipTimeout, "ownership-timeout", deployOwnershipBudget, "longest one data directory ownership change may take")
	fs.Var(&setFlags, "set", "set any config key (repeatable section.key=value)")
	_ = fs.Parse(args)
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "api-ips":
			options.apiIPsSet = true
		case "acme-accept-tos":
			options.acmeAcceptTOSSet = true
		case "acme-email":
			options.acmeEmailSet = true
		}
	})
	options.setAssignments = deployAssignments(os.Getenv("ANVIL_SET"), setFlags)
	return options
}

func repeatedDeployFlag(args []string) string {
	valueFlags := map[string]bool{
		"config-dir": true, "data-dir": true, "install-dir": true, "sidecars": true,
		"nodes": true, "seed": true, "name": true, "public-url": true,
		"mode": true, "ownership-timeout": true, "api-host": true, "api-ips": true, "gateway-peers": true, "acme-email": true,
	}
	singletons := map[string]bool{
		"guided": true, "dry-run": true, "skip-health": true, "auto-update": true,
		"acme-accept-tos": true,
	}
	for name := range valueFlags {
		singletons[name] = true
	}
	seen := make(map[string]bool)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		if at := strings.IndexByte(name, '='); at >= 0 {
			name = name[:at]
		}
		if !singletons[name] || name == "set" {
			continue
		}
		if seen[name] {
			return name
		}
		seen[name] = true
		if valueFlags[name] && !strings.Contains(arg, "=") && i+1 < len(args) {
			i++
		}
	}
	return ""
}

func resolveDeployOptions(options deployOptions) ([]string, []deployPlan) {
	nodeList := parseNodeList(options.nodes)
	if len(nodeList) == 0 {
		fatal("--nodes must be a, b, or ab")
	}
	var apiIPs []string
	if options.mode == "gateway" {
		var err error
		apiIPs, err = resolveDeployAPIIPs(options.apiIPs, options.apiIPReader)
		if err != nil {
			fatal(err.Error())
		}
	}
	gatewayArgs := resolveGatewayDeployArgs(options.mode, options.apiHost, options.gatewayPeers, options.acmeAcceptTOS, options.acmeEmail, options.acmeAcceptTOSSet, options.acmeEmailSet, apiIPs...)
	plans := make([]deployPlan, 0, len(nodeList))
	for _, node := range nodeList {
		plan, err := resolveDeployPlan(options.mode, node, options.configDir, nodeDataDir(options.dataBase, node), options.installDir, options.seedPeer, options.nodeName, options.publicURL, options.apiHost, gatewayArgs, options.setAssignments)
		if err != nil {
			fatal("--set: " + err.Error())
		}
		plans = append(plans, plan)
	}
	if options.sidecarFile != "" {
		if err := prepareDeploySidecars(options.sidecarFile, plans, options.configDir); err != nil {
			fatal("--sidecars: " + err.Error())
		}
	}
	// Each node's cap passed alone; two nodes on one disk must also fit together.
	allOpts := make([]storage.Options, 0, len(plans))
	for _, plan := range plans {
		allOpts = append(allOpts, plan.storageOpts)
	}
	if err := storage.CheckCaps(allOpts); err != nil {
		fatal("--set: " + err.Error())
	}
	return nodeList, plans
}

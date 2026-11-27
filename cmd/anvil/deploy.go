package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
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

var unitTmpl = template.Must(template.New("unit").Parse(`[Unit]
Description=Anvil {{.DisplayName}}
After=network-online.target{{if eq .Node "b"}}
After=anvil-a.service{{end}}
Wants=network-online.target

[Service]
Type=simple
User=anvil
Group=anvil
WorkingDirectory={{.InstallDir}}
# Pre-start self-heal: kill any orphan anvil processes that would hold
# LevelDB LOCK files and prevent this service instance from starting.
# Failure here must NOT block startup — runLocksOnly exits 0 even if
# the scan errors, so ExecStartPre never triggers a crash loop itself.
ExecStartPre={{.InstallDir}}/anvil doctor --locks-only
ExecStart={{.InstallDir}}/anvil -config {{.ConfigDir}}/node-{{.Node}}.toml
EnvironmentFile={{.ConfigDir}}/node-{{.Node}}.env
Restart=on-failure
RestartSec=5
KillMode=control-group
KillSignal=SIGTERM
TimeoutStopSec=30
FinalKillSignal=SIGKILL
LimitNOFILE=65536

# Security hardening
ProtectSystem=strict
ProtectHome=true
ReadWritePaths={{.DataDir}}
NoNewPrivileges=true
# Private /tmp: wallet-toolbox's SQLite needs a writable temp dir for
# sort/temp-table ops on larger wallet DBs. Without this, ProtectSystem=strict
# makes /tmp read-only and SQLite returns "disk I/O error: permission denied"
# during CreateAction calls. Discovered in v3.0.0 production (anvil-a 443MB
# wallet); fix shipped in v3.0.1.
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`))

func renderUnit(node, configDir, dataDir, installDir string) string {
	var buf bytes.Buffer
	displayName := "Prime (seed node)"
	if node == "b" {
		displayName = "One (peer node)"
	}
	_ = unitTmpl.Execute(&buf, map[string]string{
		"Node":        node,
		"DisplayName": displayName,
		"ConfigDir":   configDir,
		"DataDir":     dataDir,
		"InstallDir":  installDir,
	})
	return buf.String()
}

func renderConfig(node, dataDir, seedPeer, nodeName, publicURL, configDir string) string {
	meshPort := "8333"
	apiPort := "9333"
	seeds := "seeds = []"
	paymentSats := "0" // default: free infrastructure

	if node == "b" {
		meshPort = "8334"
		apiPort = "9334"
		seeds = `seeds = ["ws://127.0.0.1:8333"]`
	}

	// Node name: --name flag > auto-generated from identity pubkey
	name := nodeName
	if name == "" {
		name = autoNodeName(node, configDir)
	}

	// Override seeds if --seed was provided
	if seedPeer != "" {
		seeds = fmt.Sprintf(`seeds = ["%s"]`, seedPeer)
	}

	// Public URL — use provided value, or auto-detect public IP
	publicURLLine := ""
	if publicURL != "" {
		publicURLLine = fmt.Sprintf("public_url = \"%s\"\n", publicURL)
	} else {
		if ip := detectPublicIP(); ip != "" {
			publicURLLine = fmt.Sprintf("public_url = \"http://%s:%s\"\n", ip, apiPort)
			fmt.Printf("  detected public IP: %s\n", ip)
		}
	}

	return fmt.Sprintf(`# Anvil Node %s
[node]
name = "%s"
data_dir = "%s"
listen = "0.0.0.0:%s"
api_listen = "0.0.0.0:%s"
%s
[mesh]
%s

[bsv]
nodes = ["seed.bitcoinsv.io:8333", "seed.satoshisvision.network:8333"]
# header_stale_after_secs = 1800
# Default 1800s; a node behind by more than this consults the trusted fallback even if a P2P peer is still connected.
# Mesh header self-heal (ON by default): when all BSV P2P peers fail a sync round
# or the stored tip is stale, catch up over HTTPS from a TRUSTED Anvil peer. A default peer is baked
# into the binary (active on upgrade, no edit needed). Add your own trusted peers
# below (tried first), or set header_fallback_disabled = true to turn it off.
# Headers are PoW + most-work validated but NOT DAA-validated, so any URL must be
# https (trusted like a [bsv] node). A healthy, advancing P2P tip never calls it.
# header_fallback_peers = ["https://my-other-node.example"]
# header_fallback_disabled = false

[arc]
enabled = true
url = "https://arc.gorillapool.io"

[junglebus]
enabled = true
url = "junglebus.gorillapool.io"

[overlay]
enabled = true
topics = ["anvil:mainnet"]

[envelopes]
max_ephemeral_ttl = 3600
max_durable_size = 65536

[api]
explorer_origin = "ce15872085966376ffe4479ecf32d88fc6be026aed0246054bf7bfaab2ea756a_0"
rate_limit = 100
payment_satoshis = %s
trust_proxy = false

[api.app_payments]
allow_passthrough = true
allow_split = true
allow_token_gating = true
max_app_price_sats = 10000
`, strings.ToUpper(node), name, dataDir, meshPort, apiPort, publicURLLine, seeds, paymentSats)
}

// ── Health check ──

func healthCheck(port string) bool {
	url := fmt.Sprintf("http://127.0.0.1:%s/status", port)
	for attempt := 0; attempt < 6; attempt++ {
		resp, err := http.Get(url)
		if err == nil && resp.StatusCode == 200 {
			_ = resp.Body.Close()
			fmt.Printf("  ✓ :%s responding\n", port)
			return true
		}
		time.Sleep(2 * time.Second)
	}
	fmt.Printf("  ✗ :%s not responding after 12s\n", port)
	return false
}

// ── Helpers ──

func parseNodeList(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "a":
		return []string{"a"}
	case "b":
		return []string{"b"}
	case "ab", "both":
		return []string{"a", "b"}
	}
	return nil
}

func nodeDataDir(base, node string) string {
	if node == "a" {
		return filepath.Join(base, "anvil")
	}
	return filepath.Join(base, "anvil-b")
}

func serviceName(node string) string { return "anvil-" + node }

func apiPort(node string) string {
	if node == "b" {
		return "9334"
	}
	return "9333"
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func assertRoot() {
	if os.Geteuid() != 0 {
		fatal("anvil deploy requires root (use sudo)")
	}
}

func stopServices(nodes []string) {
	for _, n := range nodes {
		_ = exec.Command("systemctl", "stop", serviceName(n)).Run() // ignore errors
	}
	time.Sleep(2 * time.Second) // wait for processes to exit
}

func run(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("  warning: %s %v: %v\n", name, args, err)
	}
}

// copyFile copies src to dst atomically. Writes to <dst>.new first, then
// renames over dst. Safe to call while the existing dst binary is
// currently executed by one or more processes — Linux's ETXTBSY only
// applies to writes that truncate-and-open a running binary, not to a
// rename-over operation. This lets `anvil deploy` replace the binary
// without having to stop every service first (and without failing on
// services it doesn't know about, like legacy unit names).
func copyFile(src, dst string, perm os.FileMode) {
	if err := atomicCopyFile(src, dst, perm); err != nil {
		fatal(err.Error())
	}
}

func atomicCopyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source binary: %w", err)
	}
	defer in.Close()

	staging := dst + ".new"
	_ = os.Remove(staging) // clean up any prior failed attempt
	out, err := os.OpenFile(staging, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create staging binary: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(staging)
		return fmt.Errorf("write staging binary: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(staging)
		return fmt.Errorf("close staging binary: %w", err)
	}
	if err := os.Rename(staging, dst); err != nil {
		_ = os.Remove(staging)
		return fmt.Errorf("atomic rename staging over dst: %w", err)
	}
	return nil
}

func chownRecursive(path, username string) {
	_ = exec.Command("chown", "-R", username+":"+username, path).Run()
}

func chown(path, username string) {
	_ = exec.Command("chown", username+":"+username, path).Run()
}

func generateWIF() (wif string, identityPub string) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		fatal("failed to generate private key: " + err.Error())
	}
	return key.Wif(), hex.EncodeToString(key.PubKey().Compressed())
}

func autoNodeName(node, configDir string) string {
	// Try to read identity pubkey from the env file
	envFile := filepath.Join(configDir, fmt.Sprintf("node-%s.env", node))
	data, err := os.ReadFile(envFile)
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "ANVIL_IDENTITY_WIF=") {
				wif := strings.TrimPrefix(line, "ANVIL_IDENTITY_WIF=")
				if key, err := ec.PrivateKeyFromWif(wif); err == nil {
					pubHex := hex.EncodeToString(key.PubKey().Compressed())
					if len(pubHex) >= 8 {
						return fmt.Sprintf("anvil-%s", pubHex[:8])
					}
				}
			}
		}
	}
	// Fallback: hostname
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "anvil-node"
}

func detectPublicIP() string {
	services := []string{
		"https://ifconfig.me/ip",
		"https://api.ipify.org",
		"https://icanhazip.com",
	}
	// Force IPv4 — dual-stack VPSes return IPv6 by default, which breaks
	// browser access and Explorer redirects for most users.
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	for _, url := range services {
		resp, err := client.Get(url)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ip := strings.TrimSpace(string(body))
		if isValidPublicIPv4(ip) {
			return ip
		}
	}
	return ""
}

// isValidPublicIPv4 checks that a string is a valid, publicly routable IPv4 address.
// Rejects IPv6, private ranges, loopback, link-local, and garbage.
func isValidPublicIPv4(ip string) bool {
	if ip == "" || strings.Contains(ip, ":") || strings.Contains(ip, "<") {
		return false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		return false
	}
	// Reject non-public ranges
	if parsed.IsLoopback() || parsed.IsPrivate() || parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast() || parsed.IsUnspecified() {
		return false
	}
	return true
}

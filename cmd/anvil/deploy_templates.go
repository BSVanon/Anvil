package main

import (
	"bytes"
	"fmt"
	"strings"
	"text/template"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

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
# Start with no capabilities. Gateway mode adds only bind-service below.
CapabilityBoundingSet=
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
	return renderConfigFor(chainnet.Mainnet, node, dataDir, seedPeer, nodeName, publicURL, configDir)
}

// renderConfigFor is renderConfig with network n's seeds, ARC URL, default
// topic and explorer origin (internal/chainnet and the release defaults).
// On mainnet it renders the bytes renderConfig always has.
func renderConfigFor(n chainnet.Network, node, dataDir, seedPeer, nodeName, publicURL, configDir string) string {
	chain, release := chainnet.For(n), config.ReleaseDefaultsFor(n)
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
		seeds = fmt.Sprintf(`seeds = ["%s"]`, tomlEscapeString(seedPeer))
	}

	// Public URL is set only when the operator provided one. Deployment never
	// contacts an outside service to infer host networking.
	publicURLLine := ""
	if publicURL != "" {
		publicURLLine = fmt.Sprintf("public_url = \"%s\"\n", tomlEscapeString(publicURL))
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
nodes = %s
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
url = "%s"

[junglebus]
enabled = true
url = "junglebus.gorillapool.io"

[overlay]
enabled = true
topics = %s

[envelopes]
max_ephemeral_ttl = 3600
max_durable_size = 65536

[api]
explorer_origin = "%s"
rate_limit = 100
payment_satoshis = %s
trust_proxy = false

[api.app_payments]
allow_passthrough = true
allow_split = true
allow_token_gating = true
max_app_price_sats = 10000
`, strings.ToUpper(node), tomlEscapeString(name), dataDir, meshPort, apiPort, publicURLLine, seeds,
		tomlStringArray(chain.P2PSeeds), tomlEscapeString(chain.ARCURL), tomlStringArray([]string{chain.DefaultTopic}),
		release.ExplorerOrigin, paymentSats)
}

func deployAssignments(environment string, flags []string) []string {
	assignments := make([]string, 0, len(flags)+1)
	for _, line := range strings.Split(environment, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			assignments = append(assignments, line)
		}
	}
	return append(assignments, flags...)
}

func applyDeployAssignments(rendered string, assignments []string) (string, error) {
	var err error
	var keys []string
	for _, text := range assignments {
		assignment, parseErr := settings.ParseAssignment(config.Config{}, text)
		if parseErr != nil {
			return "", parseErr
		}
		keys = append(keys, assignment.Key)
		rendered, err = settings.ApplyText(rendered, assignment)
		if err != nil {
			return "", err
		}
	}
	effective, err := config.Parse([]byte(rendered))
	if err != nil {
		return "", fmt.Errorf("rendered config is invalid: %w", err)
	}
	if err := config.AlertLabelWriteCheck(keys, effective); err != nil {
		return "", err
	}
	return rendered, nil
}

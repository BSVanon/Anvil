package main

import (
	"fmt"
	"net"
)

func showFinal(deps guidedDeps, mode string, layout guidedLayout, identity, address string, sync guidedSyncResult) {
	clearGuidedScreen(deps)
	fmt.Fprint(deps.out, `


       ╔═══════════════════════════════════════════════════════╗
       ║                                                       ║
       ║              ◆  YOUR NODE IS LIVE  ◆                  ║
       ║                                                       ║
       ╚═══════════════════════════════════════════════════════╝


`)
	if sync.synced {
		fmt.Fprintln(deps.out, "  Headers are synced. Your node is connected to the Anvil")
	} else {
		fmt.Fprintln(deps.out, "  Headers are still syncing in the background. Your node is connected to the Anvil")
	}
	fmt.Fprint(deps.out, `  mesh and peering with other nodes automatically.


`)
	if address != "" && mode != "gateway" {
		fmt.Fprint(deps.out, `  LAST STEP: Claim your funds

  If you've already sent BSV to your address and it has
  at least 1 confirmation, run this command to import
  the funds into your node's wallet:

`)
		fmt.Fprintf(deps.out, "    curl -X POST %s/wallet/scan \\\n", layout.apiBase)
		fmt.Fprintf(deps.out, "      -H \"Authorization: Bearer $(sudo anvil token -config %s)\"\n\n", layout.configPath)
		fmt.Fprint(deps.out, `  Run this any time you send more funds to your node.


`)
	}
	fmt.Fprint(deps.out, `  ─────────────────────────────────────────────────────────

  YOUR NODE

`)
	if address != "" {
		fmt.Fprintf(deps.out, "    Address:     %s\n", address)
	}
	if identity != "" {
		fmt.Fprintf(deps.out, "    Identity:    %s\n", identity)
	}
	fmt.Fprintf(deps.out, "    API:         %s\n", layout.displayStatus)
	fmt.Fprintf(deps.out, "    Config:      %s\n", layout.configPath)
	fmt.Fprintf(deps.out, "    Private key: %s\n\n", layout.envPath)
	if mode == "gateway" {
		fmt.Fprint(deps.out, `  ─────────────────────────────────────────────────────────

  PAIR WITH ANOTHER GATEWAY

  This node peers only with the gateways you name — no public
  mesh, no public listing. Get the exact command to hand to
  your other gateway's operator:

`)
		fmt.Fprintf(deps.out, "    sudo anvil gateway info -config %s\n\n", layout.configPath)
		fmt.Fprint(deps.out, "  Allow a site once you know its domain or on-chain origin:\n\n")
		fmt.Fprintf(deps.out, "    sudo anvil gateway site add -config %s <domain-or-origin>\n\n", layout.configPath)
	}
	fmt.Fprint(deps.out, `  ─────────────────────────────────────────────────────────

  USEFUL COMMANDS

    anvil help                                 All commands
`)
	fmt.Fprintf(deps.out, "    sudo anvil info -config %s                            Node info\n", layout.configPath)
	fmt.Fprintf(deps.out, "    sudo anvil doctor -config %s                          Diagnostics\n", layout.configPath)
	fmt.Fprint(deps.out, `    sudo journalctl -u anvil-a -f              Live logs
    sudo systemctl restart anvil-a             Restart

  ─────────────────────────────────────────────────────────

  RENAME YOUR NODE

`)
	if layout.nameFromEnv {
		fmt.Fprintf(deps.out, "  Your node is named %q (set by ANVIL_NAME).\n", layout.nodeName)
	} else {
		fmt.Fprint(deps.out, "  Your node was auto-named from its identity key.\n")
	}
	fmt.Fprint(deps.out, "  To give it a different name:\n\n")
	fmt.Fprintf(deps.out, "    sudo anvil config set -config %s --base 'node.name=\"<new name>\"'\n", layout.configPath)
	fmt.Fprint(deps.out, `    sudo systemctl restart anvil-a

  ─────────────────────────────────────────────────────────

    OPEN YOUR FIREWALL

`)
	if mode == "gateway" {
		fmt.Fprintf(deps.out, "    Ports %s (mesh) and %s (API) should be open only to your\n", layout.meshPort, layout.apiPort)
		fmt.Fprint(deps.out, `    peer gateways' addresses — this is a closed network, not a
    public mesh node.

    Ports 80 and 443 are bound now and must be open to the internet:
    80 for ACME certificate issuance, 443 for site traffic.

`)
	} else {
		fmt.Fprintf(deps.out, "    Ports %s (mesh) and %s (API) MUST be open for\n", layout.meshPort, layout.apiPort)
		fmt.Fprint(deps.out, `    inbound connections or your node cannot join the mesh.

`)
		fmt.Fprintf(deps.out, "      sudo ufw allow %s/tcp\n", layout.meshPort)
		fmt.Fprintf(deps.out, "      sudo ufw allow %s/tcp\n\n", layout.apiPort)
	}
	fmt.Fprint(deps.out, `  ─────────────────────────────────────────────────────────

  YOUR EXPLORER

  Visit your node's explorer in a browser:

`)
	explorerURL := layout.explorerURL
	if explorerURL == "" {
		explorerURL = "http://" + net.JoinHostPort(layout.explorerHost, layout.apiPort) + "/explorer"
	}
	fmt.Fprintf(deps.out, "    %s\n\n", explorerURL)
	fmt.Fprint(deps.out, "  To log in and manage your wallet from the Explorer:\n\n")
	fmt.Fprintf(deps.out, "    sudo anvil token -config %s    → copy the token → paste in Explorer → Node Login\n\n\n", layout.configPath)
	fmt.Fprintln(deps.out, "  Welcome to the Anvil mesh. ◆")
}

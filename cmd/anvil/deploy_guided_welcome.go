package main

import (
	"fmt"
	"time"
)

func clearGuidedScreen(deps guidedDeps) {
	if deps.terminal {
		fmt.Fprint(deps.out, "\033[H\033[2J")
	}
}

func pauseGuided(deps guidedDeps) error {
	if deps.unattended() {
		return nil
	}
	fmt.Fprintln(deps.out, "\n  press enter to continue...")
	_, err := readLine(deps.in, deps.out, "")
	return err
}

func (deps guidedDeps) unattended() bool {
	return deps.env("ANVIL_UNATTENDED") == "1"
}

func showWelcome(deps guidedDeps) {
	clearGuidedScreen(deps)
	fmt.Fprint(deps.out, `

       ╔═══════════════════════════════════════════════════════╗
       ║                                                       ║
       ║              ▄▀█ █▄░█ █░█ █ █░░                      ║
       ║              █▀█ █░▀█ ▀▄▀ █ █▄▄                      ║
       ║                                                       ║
       ║          BSV SPV Node · x402 Payments · Mesh          ║
       ║                                                       ║
       ╚═══════════════════════════════════════════════════════╝


  Welcome. This script will turn this machine into an
  Anvil mesh node in about 3 minutes.

  What happens next:

    ▸ Download the Anvil binary (with checksum verification)
    ▸ Generate your node's unique identity
    ▸ Sync BSV block headers
    ▸ Show your wallet address to fund
`)
	switch deps.env("ANVIL_MODE") {
	case "gateway":
	case "standard":
		fmt.Fprint(deps.out, `
  You will need about 1,000,000 satoshis (~$0.50 USD)
  to fund the node's wallet. Have a BSV wallet ready.
`)
	default:
		fmt.Fprintln(deps.out, "\n  A standard node needs about 1,000,000 satoshis (~$0.50 USD) in its wallet; a gateway needs none.")
	}
}

func showNodeType(deps guidedDeps) {
	clearGuidedScreen(deps)
	fmt.Fprint(deps.out, `

  Node type:

    1) Standard (default)
    2) Gateway

`)
}

func showInstallStart(deps guidedDeps) {
	clearGuidedScreen(deps)
	fmt.Fprintf(deps.out, `

  ━━━ STEP 1 of %d: Installing Anvil ━━━


  Generating identity and configuring services...

`, guidedStepTotal(deps))
}

func showInstallComplete(deps guidedDeps, configDir string) {
	fmt.Fprint(deps.out, `
    ✓ Binary downloaded and installed
    ✓ Identity generated
`)
	fmt.Fprintf(deps.out, "    ✓ Config written to %s/\n", configDir)
	fmt.Fprint(deps.out, `
    ✓ Systemd service created and started


    Installation complete.

`)
	deps.sleep(2 * time.Second)
}

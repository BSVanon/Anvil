package main

import (
	"fmt"
	"io"
)

func showFunding(deps guidedDeps, configPath, address string) {
	clearGuidedScreen(deps)
	fmt.Fprint(deps.out, `

  ━━━ STEP 3 of 4: Fund Your Node ━━━


  Your node needs BSV to operate. Send 1,000,000 satoshis
  (about $0.50 USD) to this address:


`)
	if address != "" {
		fmt.Fprintln(deps.out, "       ┌──────────────────────────────────────────┐")
		fmt.Fprintln(deps.out, "       │                                          │")
		fmt.Fprintf(deps.out, "       │   %s   │\n", address)
		fmt.Fprintln(deps.out, "       │                                          │")
		fmt.Fprintln(deps.out, "       └──────────────────────────────────────────┘")
	} else {
		fmt.Fprintln(deps.out, "  Could not derive address. Run manually:")
		fmt.Fprintf(deps.out, "    sudo anvil info -config %s\n", configPath)
	}
	fmt.Fprint(deps.out, `

  After sending, wait for 1 confirmation.

  While you wait, your node is syncing block headers
  in the background. We'll show you the progress next.
`)
}

func showGatewayFundingSkip(w io.Writer, configPath string) {
	fmt.Fprintln(w, "  Gateway mode never spends from this node's wallet — no funding needed.")
	fmt.Fprintf(w, "  Find its address later with: sudo anvil info -config %s\n", configPath)
}

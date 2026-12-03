package main

import "fmt"

func showIdentity(deps guidedDeps, envPath, identity string, unattended bool) {
	clearGuidedScreen(deps)
	fmt.Fprintf(deps.out, `

  ━━━ STEP 2 of %d: Your Node Identity ━━━


    ╔════════════════════════════════════════════════════╗
    ║                                                    ║
    ║   BACK UP THIS PRIVATE KEY NOW.                    ║
    ║   It is your node's identity.                      ║
    ║                                                    ║
    ╚════════════════════════════════════════════════════╝


  Your private key (WIF) is saved on this server in:

`, guidedStepTotal(deps))
	fmt.Fprintf(deps.out, "    %s\n\n", envPath)
	fmt.Fprint(deps.out, `  The node reads it from there on every start. To view it and save
  a copy somewhere safe (password manager or an offline note), run:

`)
	fmt.Fprintf(deps.out, "    sudo cat %s\n\n", envPath)
	fmt.Fprint(deps.out, `  If that file is ever lost and you have no backup, the identity
  cannot be recovered.

`)
	if identity != "" {
		fmt.Fprintf(deps.out, "  Public identity: %s\n\n", identity)
	}
	fmt.Fprintln(deps.out)
	if unattended {
		fmt.Fprintln(deps.out, "  Unattended mode: continuing without waiting for acknowledgement.")
		fmt.Fprintf(deps.out, "  Back up %s now.\n\n", envPath)
	}
}

package main

import (
	"log"
	"os"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// tightenDataDirsAtStart makes the data directory and its immediate child
// directories owner-only, for the directories this daemon's account owns.
// It runs before any store opens. A failure is logged and never stops the
// node: the umask already protects what the node creates from here on.
func tightenDataDirsAtStart(dataDir string) {
	report, err := privateDataDirs(dataDir, os.Geteuid(), true, 0o077)
	if err != nil {
		log.Printf("WARNING: could not make the data directory private: %s", netguard.ErrorClass(err))
	}
	if report.RootForeign {
		log.Printf("WARNING: the data directory is not owned by the node user and other accounts can access it; set the data directory's owner to the node user, then restart")
	}
	if len(report.Failed) > 0 {
		log.Printf("WARNING: %d data director(ies) could not be made owner-only", len(report.Failed))
	}
	if len(report.Changed) > 0 || report.ForeignChildren > 0 {
		log.Printf("data directory: %d director(ies) made owner-only, %d owned by another user left alone", len(report.Changed), report.ForeignChildren)
	}
}

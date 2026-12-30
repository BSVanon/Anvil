package main

import "flag"

type doctorOptions struct {
	configPath     string
	yes            bool
	locksOnly      bool
	noFix          bool
	jsonOut        bool
	reportJSON     bool
	upgradeJournal bool
	// writeRootObservation is the root timer's run: write each node's root
	// observation file and nothing else.
	writeRootObservation bool
}

func parseDoctorOptions(args []string) doctorOptions {
	upgradeJournal := len(args) == 2 && (args[0] == "--yes" || args[0] == "--report-json") && args[1] == doctorUpgradeJournalFlag
	if upgradeJournal {
		args = args[:1]
	}
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	configPath := fs.String("config", defaultConfigPath(), "path to config file")
	yes := fs.Bool("yes", false, "apply remediations without prompting (for scripts / automation)")
	locksOnly := fs.Bool("locks-only", false, "only resolve orphan-lock contention; skip other checks; safe for systemd ExecStartPre")
	noFix := fs.Bool("no-fix", false, "diagnostic-only mode (historical behavior; default is interactive fix)")
	jsonOut := fs.Bool("json", false, "print machine-readable recorded warnings")
	reportJSON := fs.Bool("report-json", false, "print the structured doctor report without repairs")
	writeRootObservation := fs.Bool("write-root-observation", false, "as root, write each node's root observation file for its own doctor report, then exit")

	// Legacy aliases — silently accepted for backward compatibility.
	_ = fs.Bool("fix", false, "[alias] default behavior since v2.3.0")
	fixLocksLegacy := fs.Bool("fix-locks-only", false, "[alias] equivalent to --locks-only since v2.3.0")
	_ = fs.Parse(args)
	return doctorOptions{
		configPath:     *configPath,
		yes:            *yes,
		locksOnly:      *locksOnly || *fixLocksLegacy,
		noFix:          *noFix,
		jsonOut:        *jsonOut,
		reportJSON:     *reportJSON,
		upgradeJournal: upgradeJournal,

		writeRootObservation: *writeRootObservation,
	}
}

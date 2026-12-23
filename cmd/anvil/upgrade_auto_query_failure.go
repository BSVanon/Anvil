package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// errNodeUnitQuery stops every automatic-update path for the box while
// systemd cannot report a node unit: that node's stored policy (an off, say)
// is unknown, and the binary is shared. The judgments still come back with
// the unit's fixed reason, so doctor and stderr name it.
var errNodeUnitQuery = errors.New("systemd could not report a node unit")

// appendQueryFailure records a hard `systemctl show` failure as that unit's
// own refusal (nodeReasonQuery). A unit the files on disk show to be a
// helper, not a node, stays contained to itself; any other unit, including
// one that cannot be classified, blocks the box (blocks is true).
func appendQueryFailure(deps autoUpdateDeps, judgments []nodeJudgment, service string) ([]nodeJudgment, bool) {
	unit, _ := classifyAnvilUnit(deps.paths.systemdDir, service, filepath.Join(deps.paths.systemdDir, service+".service"))
	return append(judgments, nodeJudgment{Service: service, Reason: nodeReasonQuery}), unit.kind != nonNodeUnit
}

// reportQueryFailures names every unit whose query failed on standard error.
func reportQueryFailures(judgments []nodeJudgment) {
	for _, judgment := range judgments {
		if judgment.Reason == nodeReasonQuery {
			fmt.Fprintf(os.Stderr, "automatic update: %s: %s\n", judgment.Service, nodeReasonMessage(judgment.Reason))
		}
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/errclass"
)

const (
	doctorCaptureLimit             = 256 << 10
	doctorUpgradeJournalFlag       = "--upgrade-journal"
	doctorObservationWarningPrefix = "anvil-upgrade-observation: "
)

var errDoctorReportInvalid = errors.New("invalid post-upgrade doctor report")

// doctorCapture drains a child pipe through the limit and records overflow.
type doctorCapture struct {
	buf       bytes.Buffer
	truncated bool
	keepTail  bool
}

func (c *doctorCapture) Write(p []byte) (int, error) {
	if c.keepTail {
		// Observation results are written at the end of the repair, after
		// earlier stderr output that may already have filled the capture.
		tail := p[max(0, len(p)-doctorCaptureLimit):]
		c.buf.Next(max(0, c.buf.Len()+len(tail)-doctorCaptureLimit))
		_, _ = c.buf.Write(tail)
		return len(p), nil
	}
	keep := min(len(p), doctorCaptureLimit-c.buf.Len())
	_, _ = c.buf.Write(p[:keep])
	c.truncated = c.truncated || keep < len(p)
	return len(p), nil
}

func runPostUpgradeDoctor(binary string, automatic bool, timeout time.Duration) bool {
	step("Running post-upgrade self-heal (anvil doctor --yes)")
	if !automatic {
		if err := runWithTimeout(timeout, binary, os.Stdout, os.Stderr, "doctor", "--yes"); err != nil {
			fmt.Printf("    WARNING: post-upgrade doctor reported unresolved issues: %v\n", err)
			return true
		}
		return false
	}

	observation, repairErr := captureUpgradeDoctor(binary, "--yes", timeout)
	printUpgradeObservationWarnings(observation)
	if repairErr != nil {
		fmt.Printf("    WARNING: post-upgrade doctor reported unresolved issues (%s)\n", upgradeProcessExitReason(repairErr))
	} else {
		ok("Post-upgrade doctor completed")
	}

	data, reportErr := captureUpgradeDoctor(binary, "--report-json", timeout)
	if reportErr == nil {
		reportErr = printUpgradeDoctorRows(data)
	}
	if reportErr != nil {
		reason := upgradeProcessExitReason(reportErr)
		if errors.Is(reportErr, errDoctorReportInvalid) {
			reason = "invalid_report " + reason
		}
		fmt.Printf("    WARNING: post-upgrade doctor report unavailable (%s)\n", reason)
	}
	fmt.Println("    run `sudo anvil doctor` for details")
	return repairErr != nil
}

func captureUpgradeDoctor(binary, flag string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stdout doctorCapture
	stderr := doctorCapture{keepTail: flag == "--yes"}
	cmd := exec.CommandContext(ctx, binary, "doctor", flag, doctorUpgradeJournalFlag)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if flag == "--yes" {
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
			// A descendant kept a pipe open after the repair exited successfully.
			err = nil
		} else if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		return stderr.buf.Bytes(), err
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if stdout.truncated {
		return nil, errDoctorReportInvalid
	}
	return stdout.buf.Bytes(), nil
}

func writeUpgradeObservationWarning(operation string, err error) {
	fmt.Fprintf(os.Stderr, "%s%s (%s)\n", doctorObservationWarningPrefix, operation, errclass.ErrorClass(err))
}

func printUpgradeObservationWarnings(data []byte) {
	for _, line := range strings.Split(string(data), "\n") {
		warning, ok := strings.CutPrefix(line, doctorObservationWarningPrefix)
		if !ok {
			continue
		}
		operation, class, ok := strings.Cut(warning, " (")
		if !ok || (operation != "doctor observation units" && operation != "doctor root observation") {
			continue
		}
		class, ok = strings.CutSuffix(class, ")")
		if !ok {
			continue
		}
		switch class {
		case errclass.ClassRefused, errclass.ClassOnionNeedsProxy, errclass.ClassProxyUnreachable,
			errclass.ClassTimeout, errclass.ClassDNS, errclass.ClassConnect, errclass.ClassCanceled, errclass.ClassTLS,
			errclass.ClassDiskFull, errclass.ClassPermission, errclass.ClassNotFound, errclass.ClassReadOnly, errclass.ClassOther:
			fmt.Printf("    WARNING: %s failed (error_class=%s)\n", operation, class)
		}
	}
}

func printUpgradeDoctorRows(data []byte) error {
	var report struct {
		Results []struct {
			Section string        `json:"section"`
			ID      string        `json:"id"`
			Status  doctor.Status `json:"status"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &report); err != nil || report.Results == nil {
		return errDoctorReportInvalid
	}
	for _, row := range report.Results {
		safe, known := doctor.SanitizeResult(doctor.Result{ID: row.ID, Status: row.Status})
		switch row.Status {
		case doctor.StatusOK, doctor.StatusWarn, doctor.StatusFail, doctor.StatusSkipped, doctor.StatusRootOnly:
		default:
			return errDoctorReportInvalid
		}
		if !known || row.Section != safe.Section {
			return errDoctorReportInvalid
		}
	}
	for _, row := range report.Results {
		if row.Status != doctor.StatusOK {
			id := row.ID
			if doctor.IsNamedSidecarID(id) {
				id = "sidecar.configured_entry"
			}
			fmt.Printf("    doctor: section=%s id=%s status=%s\n", row.Section, id, row.Status)
		}
	}
	return nil
}

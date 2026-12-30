package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
)

func upgradeDiagnostic(message string, err error) string {
	return fmt.Sprintf("%s (error_class=%s)", message, errclass.ErrorClass(err))
}

func printUpgradeWarning(automatic bool, message string, err error) {
	if automatic {
		fmt.Printf("    WARNING: %s\n", upgradeDiagnostic(message, err))
	} else {
		fmt.Printf("    WARNING: %s: %v\n", message, err)
	}
}

// upgradeDiagnosticError carries an automatic installer's fixed diagnostic
// across the shared installer boundary while retaining the original cause.
type upgradeDiagnosticError struct {
	message string
	cause   error
}

func (e *upgradeDiagnosticError) Error() string { return e.message }
func (e *upgradeDiagnosticError) Unwrap() error { return e.cause }

func newUpgradeDiagnosticError(message string, err error) error {
	return &upgradeDiagnosticError{message: message, cause: err}
}

func automaticInstallFailureMessage(err error) string {
	var diagnostic *upgradeDiagnosticError
	var binary *newBinaryCheckError
	var rollback *cleanRollbackError
	switch {
	case errors.As(err, &diagnostic):
		return diagnostic.message
	case errors.As(err, &binary):
		return upgradeDiagnostic("new binary failed to run; release skipped", err)
	case errors.As(err, &rollback):
		return upgradeDiagnostic("upgrade health check failed; previous binary restored and services healthy", err)
	case errors.Is(err, errAutomaticPolicyLock):
		return "automatic-update policy lock unavailable"
	}
	// Preserve the observation's verification category for both release
	// sources. This text test selects a fixed message and emits no error text.
	raw := err.Error()
	if strings.Contains(raw, "signature") || strings.Contains(raw, "checksum") {
		return upgradeDiagnostic("release signature or checksum verification failed", err)
	}
	return upgradeDiagnostic("upgrade installation failed; run sudo anvil doctor and inspect the affected services", err)
}

func healthErrorDetail(automatic bool, message string, err error) string {
	if automatic {
		return upgradeDiagnostic(message, err)
	}
	return fmt.Sprintf("%s: %v", message, err)
}

type upgradeStatusVersionError struct {
	url, reported, expected string
}

func (e *upgradeStatusVersionError) Error() string {
	return fmt.Sprintf("GET %s reported version %q, expected %q", e.url, e.reported, e.expected)
}

func upgradeHealthProbeDiagnostic(err error) string {
	var mismatch *upgradeStatusVersionError
	if errors.As(err, &mismatch) {
		return upgradeDiagnostic("service health probe failed: version mismatch", err)
	}
	return upgradeDiagnostic("service health probe failed", err)
}

func formatHealthFailures(failures []serviceHealthFailure, automatic bool) string {
	parts := make([]string, 0, len(failures))
	for _, failure := range failures {
		if automatic {
			parts = append(parts, failure.reason)
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", failure.unit, failure.reason))
		}
	}
	detail := strings.Join(parts, "; ")
	if automatic {
		return "upgrade health check failed: " + detail
	}
	return detail
}

func upgradeProcessExitReason(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("exit_code=%d", exit.ExitCode())
	}
	return "error_class=" + errclass.ErrorClass(err)
}

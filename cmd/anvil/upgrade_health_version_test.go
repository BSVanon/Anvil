package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHealthProbeRequiresExpectedVersion(t *testing.T) {
	responseVersion := "v3.7.1"
	client := &http.Client{Transport: upgradeHealthRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader("{\"version\":\"" + responseVersion + "\"}")),
		}, nil
	})}
	if err := probeUpgradeStatusWithClient(client, "http://node/status", "3.7.1"); err != nil {
		t.Fatalf("matching version rejected: %v", err)
	}
	if err := probeUpgradeStatusWithClient(client, "http://node/status", "v3.7.2"); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("mismatched version result=%v", err)
	}
	responseVersion = ""
	if err := probeUpgradeStatusWithClient(client, "http://node/status", "v3.7.1"); err == nil {
		t.Fatal("missing version was healthy")
	}
}

func TestRollbackHealthExpectsPreviousVersion(t *testing.T) {
	destination, backup := writeUpgradeBinaryPair(t)
	control := &recordedUpgradeControl{}
	var expected []string
	deps := control.deps(func(_ string, version string) error {
		expected = append(expected, version)
		if version == "v3.7.1" {
			return errors.New("new version unhealthy")
		}
		return nil
	})
	plan := upgradeRestartPlan{
		services: []string{"anvil-a"}, endpoints: map[string]string{"anvil-a": "http://a/status"},
		destination: destination, backup: backup, backupAvailable: true,
		targetVersion: "v3.7.1", previousVersion: "3.7.0", timeout: time.Second,
	}
	err := restartServicesWithHealth(plan, deps)
	var rollback *cleanRollbackError
	if !errors.As(err, &rollback) {
		t.Fatalf("rollback result=%v", err)
	}
	foundPrevious := false
	for _, version := range expected {
		if version == "3.7.0" {
			foundPrevious = true
		}
	}
	if !foundPrevious {
		t.Fatalf("health expectations=%v", expected)
	}
}

func TestFailedInitialStopIsWarningAndContinues(t *testing.T) {
	var calls []string
	warnings := stopUpgradeServices([]string{"anvil-a", "anvil-b"}, func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		if args[1] == "anvil-a" {
			return errors.New("job failed")
		}
		return nil
	}, nil, false)
	if !warnings || len(calls) != 2 {
		t.Fatalf("warnings=%v calls=%v", warnings, calls)
	}
}

// A manual upgrade restarts a unit that has no readable health configuration
// without rolling back and reports the upgrade as partial instead of calling
// that unit healthy; an automatic update still treats the unit as a failure.
func TestManualUpgradeReportsAnUncheckedUnitWithoutRollingBack(t *testing.T) {
	starts := 0
	deps := upgradeHealthDeps{
		probe: func(string, string) error { return nil },
		service: upgradeServiceControl{
			start: func(string) error { starts++; return nil },
			stop:  func(string) error { t.Error("a service was stopped for a rollback"); return nil },
		},
		clock: upgradeClock{now: time.Now, sleep: func(time.Duration) {}},
	}
	plan := upgradeRestartPlan{
		services:  []string{"anvil-a", "anvil-x"},
		endpoints: map[string]string{"anvil-a": "http://127.0.0.1:1/status"}, targetVersion: "v3.7.1",
		uncheckedIsWarning: true,
	}
	if err := restartServicesWithHealth(plan, deps); err != nil || starts != 2 {
		t.Fatalf("manual: err=%v starts=%d", err, starts)
	}
	if !reportRestartedServices(plan.services, plan.endpoints) {
		t.Fatal("an unchecked unit did not mark the upgrade partial")
	}
	if reportRestartedServices([]string{"anvil-a"}, plan.endpoints) {
		t.Fatal("a fully checked restart was marked partial")
	}
	plan.uncheckedIsWarning = false
	if err := restartServicesWithHealth(plan, deps); err == nil || !strings.Contains(err.Error(), "anvil-x (not checked") {
		t.Fatalf("automatic: err=%v", err)
	}
}

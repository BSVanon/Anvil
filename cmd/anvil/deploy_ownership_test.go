package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type deployExitCode int

// stubDeployOwnership replaces the recursive ownership change with a recorder
// so in-process deploy tests never run the host's chown.
func stubDeployOwnership(t *testing.T, result error) *[]string {
	t.Helper()
	saved := deployHost
	var calls []string
	deployHost.chownRecursive = func(path, username string) error {
		calls = append(calls, username+" "+path)
		return result
	}
	t.Cleanup(func() { deployHost = saved })
	return &calls
}

func testDeployPlan(t *testing.T) (deployPlan, string) {
	t.Helper()
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatal(err)
	}
	plan, err := resolveDeployPlan("standard", "a", configDir, filepath.Join(root, "data"), root, "", "node", "https://node.example.invalid", "", gatewayDeployArgs{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan.unitPath = filepath.Join(root, "anvil-a.service")
	return plan, configDir
}

// runDeployStep runs fn and returns the exit code fatal asked for (-1 when
// fn returned normally) and what it wrote to standard error.
func runDeployStep(t *testing.T, fn func()) (int, string) {
	t.Helper()
	savedExit, savedStderr := commandExit, os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	commandExit = func(code int) { panic(deployExitCode(code)) }
	os.Stderr = writer
	code := -1
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				exit, ok := recovered.(deployExitCode)
				if !ok {
					panic(recovered)
				}
				code = int(exit)
			}
		}()
		captureStdout(t, fn)
	}()
	commandExit, os.Stderr = savedExit, savedStderr
	_ = writer.Close()
	stderr, _ := io.ReadAll(reader)
	_ = reader.Close()
	return code, string(stderr)
}

func TestDeployStopsWhenDataOwnershipChangeFails(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	saved := deployHost
	t.Cleanup(func() { deployHost = saved })
	var ran []string
	deployHost.chownRecursive = func(path, username string) error {
		return chownRecursiveWithRunner(path, username, func(name string, args ...string) error {
			ran = append([]string{name}, args...)
			return errors.New("injected chown failure")
		})
	}
	code, stderr := runDeployStep(t, func() { deployResolvedPlan(plan, configDir, false) })
	if code != 1 || strings.TrimSpace(stderr) != "FATAL: set data directory ownership" {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	if want := []string{"chown", "-R", "anvil:anvil", plan.dataDir}; !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran=%v want=%v", ran, want)
	}
}

func TestDeployPreflightStopsWhenDataOwnershipChangeFails(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	stubDeployOwnership(t, errors.New("set data directory ownership"))
	code, stderr := runDeployStep(t, func() { preflightDeployPlans([]deployPlan{plan}, configDir, false) })
	if code != 1 || !strings.Contains(stderr, "FATAL: set data directory ownership") {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
}

func TestDeployDryRunChangesNoOwnership(t *testing.T) {
	plan, configDir := testDeployPlan(t)
	calls := stubDeployOwnership(t, nil)
	code, stderr := runDeployStep(t, func() {
		preflightDeployPlans([]deployPlan{plan}, configDir, true)
		deployResolvedPlan(plan, configDir, true)
	})
	if code != -1 || len(*calls) != 0 {
		t.Fatalf("exit=%d stderr=%q ownership changes=%v", code, stderr, *calls)
	}
}

package main

import (
	"fmt"
	"os"
)

type guidedDeployExit struct{ code int }

func runGuidedDeploy(options deployOptions) (output string, runErr error) {
	capture, err := os.CreateTemp("", "anvil-guided-deploy-*")
	if err != nil {
		return "", fmt.Errorf("capture deploy output: %w", err)
	}
	path := capture.Name()
	if err := capture.Chmod(0600); err != nil {
		_ = capture.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("set deploy output capture mode: %w", err)
	}
	oldStdout, oldStderr, oldExit := os.Stdout, os.Stderr, commandExit
	os.Stdout, os.Stderr = capture, capture
	commandExit = func(code int) { panic(guidedDeployExit{code: code}) }
	defer func() {
		recovered := recover()
		os.Stdout, os.Stderr, commandExit = oldStdout, oldStderr, oldExit
		_ = capture.Close()
		b, readErr := os.ReadFile(path)
		_ = os.Remove(path)
		output = string(b)
		if readErr != nil && runErr == nil {
			runErr = fmt.Errorf("read captured deploy output: %w", readErr)
		}
		if recovered == nil {
			return
		}
		if exited, ok := recovered.(guidedDeployExit); ok {
			runErr = fmt.Errorf("deploy exited with status %d", exited.code)
			return
		}
		panic(recovered)
	}()
	options.guided = false
	deployLinkedFiles = nil
	result := deployWithOptions(options)
	if result.failedRequiredSteps > 0 && result.unhealthyNodes > 0 {
		return "", fmt.Errorf("%d required systemd step(s) failed and %d node(s) failed their health check", result.failedRequiredSteps, result.unhealthyNodes)
	}
	if result.failedRequiredSteps > 0 {
		return "", fmt.Errorf("%d required systemd step(s) failed", result.failedRequiredSteps)
	}
	if result.unhealthyNodes == 1 {
		return "", fmt.Errorf("1 node failed its health check")
	}
	if result.unhealthyNodes > 1 {
		return "", fmt.Errorf("%d nodes failed their health check", result.unhealthyNodes)
	}
	return "", nil
}

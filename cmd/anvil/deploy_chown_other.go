//go:build !linux

package main

import (
	"os/exec"
	"time"
)

// deployOwnershipBudget is unused where the system chown does the walk.
var deployOwnershipBudget = 30 * time.Minute

// chownRecursive uses the system chown where the descriptor calls of the
// Linux walk do not exist. Deploy runs on Linux and macOS.
func chownRecursive(path, username string) error {
	return chownRecursiveWithRunner(path, username, func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	})
}

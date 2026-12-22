//go:build !linux && !darwin

package main

import (
	"errors"
	"os"
)

func makeDeployDir(string, os.FileMode) error {
	return errors.New("deploy directory creation requires Linux or macOS")
}

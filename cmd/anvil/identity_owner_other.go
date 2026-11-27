//go:build !linux && !darwin

package main

import "os"

// applyIdentityOwner is a no-op where file ownership has no uid and gid.
func applyIdentityOwner(*os.File, os.FileInfo) {}

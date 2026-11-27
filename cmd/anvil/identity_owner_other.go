//go:build !linux && !darwin && !freebsd

package main

import (
	"errors"
	"os"
)

type identityOwner struct {
	UID, GID int
	Valid    bool
}

func identityOwnerFromInfo(os.FileInfo) identityOwner      { return identityOwner{} }
func applyIdentityOwner(*os.File, identityOwner) error     { return nil }
func newIdentitySitesOwner() (identityOwner, error)        { return identityOwner{}, nil }
func identityOwnerMatches(os.FileInfo, identityOwner) bool { return true }
func errorsOwnerUnavailable() error                        { return errors.New("file owner information is unavailable") }

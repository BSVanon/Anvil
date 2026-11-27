//go:build linux || darwin || freebsd

package main

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

type identityOwner struct {
	UID, GID int
	Valid    bool
}

func identityOwnerFromInfo(info os.FileInfo) identityOwner {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return identityOwner{}
	}
	return identityOwner{UID: int(stat.Uid), GID: int(stat.Gid), Valid: true}
}

func applyIdentityOwner(f *os.File, owner identityOwner) error {
	if !owner.Valid {
		return errorsOwnerUnavailable()
	}
	if err := f.Chown(owner.UID, owner.GID); err != nil {
		return fmt.Errorf("chown staging file: %w", err)
	}
	return nil
}

func newIdentitySitesOwner() (identityOwner, error) {
	g, err := user.LookupGroup("anvil")
	if err != nil {
		return identityOwner{}, fmt.Errorf("look up anvil group: %w", err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return identityOwner{}, errorsOwnerUnavailable()
	}
	return identityOwner{UID: 0, GID: gid, Valid: true}, nil
}

func identityOwnerMatches(info os.FileInfo, want identityOwner) bool {
	got := identityOwnerFromInfo(info)
	return got.Valid && want.Valid && got.UID == want.UID && got.GID == want.GID
}

func errorsOwnerUnavailable() error { return fmt.Errorf("file owner information is unavailable") }

package main

import (
	"os"
	"strings"
)

// identityTargetOwner is the owner a restored file gets. A node TOML written
// at 0640 because it holds a secret is owned by root with the anvil group, as
// doctor leaves it, so the daemon can read it and other accounts cannot. The
// restore keeps the existing file's owner in every other case. If the anvil
// group is missing the restore fails rather than leave the secret readable.
func identityTargetOwner(path string, mode os.FileMode, existing identityOwner) (identityOwner, error) {
	if strings.HasSuffix(path, ".toml") && mode == 0o640 {
		return identitySitesOwner()
	}
	return existing, nil
}

package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// configSecretKeys are the node-config keys whose value is a secret. Deploy
// never writes one into the TOML (the identity goes to the 0600 env file),
// but a hand-made TOML may.
var configSecretKeys = [][2]string{{"identity", "wif"}, {"api", "auth_token"}}

// tomlSetsSecret reports whether the TOML text sets a secret key to a
// non-empty value. It never returns or prints a value. Text that does not
// parse reports false: a file the daemon cannot parse is not this check's.
func tomlSetsSecret(raw []byte) bool {
	var doc map[string]any
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return false
	}
	for _, key := range configSecretKeys {
		section, _ := doc[key[0]].(map[string]any)
		if value, ok := section[key[1]].(string); ok && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// configSecretExposure is what the doctor observed about one node TOML.
type configSecretExposure struct {
	HasSecret bool
	Exposed   bool // readable by an account other than root and the daemon's group
	Mode      fs.FileMode
}

// inspectConfigSecretFile reads the file's mode and, only when another
// account could read it, its content. daemonGID < 0 means the daemon's group
// is unknown, so any group-read bit counts as exposed.
func inspectConfigSecretFile(path string, daemonGID int) (configSecretExposure, error) {
	var result configSecretExposure
	info, err := os.Lstat(path)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, nil
	}
	result.Mode = info.Mode().Perm()
	otherBits := result.Mode&0o007 != 0
	groupBits := result.Mode&0o040 != 0 && !(daemonGID >= 0 && fileGroupID(info) == daemonGID)
	if !otherBits && !groupBits {
		return result, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return result, err
	}
	result.HasSecret = tomlSetsSecret(raw)
	result.Exposed = result.HasSecret
	return result, nil
}

// doctorConfigFilePrivacy reports a node TOML that other accounts can read
// and that sets a secret. With --yes (or an interactive yes) and root, the
// file becomes 0640, owned by root, group = the anvil account's group, so
// the daemon can still read it. A TOML with no secret is not reported.
func doctorConfigFilePrivacy(configPath string, fix, yes bool) int {
	issues := 0
	for _, path := range nodeConfigFiles(configPath) {
		issues += doctorConfigFileOne(path, fix, yes)
	}
	return issues
}

// nodeConfigFiles is the doctored config plus its node-*.toml siblings, so
// one run on a box with several nodes covers every node's file.
func nodeConfigFiles(configPath string) []string {
	files := []string{configPath}
	siblings, _ := filepath.Glob(filepath.Join(filepath.Dir(configPath), "node-*.toml"))
	for _, sibling := range siblings {
		if filepath.Clean(sibling) != filepath.Clean(configPath) {
			files = append(files, sibling)
		}
	}
	return files
}

func doctorConfigFileOne(configPath string, fix, yes bool) int {
	name := filepath.Base(configPath)
	// The unit runs with Group=anvil, so the file's group is the anvil
	// group itself, not the anvil user's primary group.
	gid := -1
	if group, err := lookupDoctorDaemonGroup("anvil"); err == nil {
		if parsed, err := strconv.Atoi(group.Gid); err == nil {
			gid = parsed
		}
	}
	state, err := inspectConfigSecretFile(configPath, gid)
	if err != nil {
		skip("%s: config file privacy not checked (%v)", name, err)
		return 0
	}
	if !state.Exposed {
		pass("%s holds no secret another account can read", name)
		return 0
	}
	fail("%s sets a secret (identity.wif or api.auth_token) and other accounts can read it (mode %04o)", name, state.Mode)
	if !fix {
		return 1
	}
	if effectiveUID() != 0 {
		warn("%s: fixing this needs root: run sudo anvil doctor --yes", name)
		return 1
	}
	if gid < 0 {
		warn("%s: cannot set the group: the %q group was not found; the file was left unchanged", name, "anvil")
		return 1
	}
	if !confirm(yes, "    Set "+name+" to mode 0640, owner root, group anvil?") {
		return 1
	}
	if err := restrictConfigSecretFile(configPath, gid); err != nil {
		fail("%s: could not restrict the config file: %v", name, err)
		return 1
	}
	pass("%s is now 0640, owner root, group anvil", name)
	return 0
}

// configSecretChown makes root the owner and gid the group. A seam, so a
// test without root can run the rest of the fix.
var configSecretChown = func(file *os.File, gid int) error { return file.Chown(0, gid) }

// restrictConfigSecretFile opens the file without following a link, then
// changes the descriptor, so the file checked is the file changed.
func restrictConfigSecretFile(path string, gid int) error {
	file, err := openNoFollow(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if err := configSecretChown(file, gid); err != nil {
		return err
	}
	return file.Chmod(0o640)
}

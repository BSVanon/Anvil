package main

import (
	"path/filepath"
	"strings"
)

// unitDropInDirNames lists the drop-in directory names systemd reads for a
// unit: its own, each dash-truncated prefix, the template's, and the
// type-wide one.
func unitDropInDirNames(unitName string) []string {
	ext := filepath.Ext(unitName)
	base := strings.TrimSuffix(unitName, ext)
	names := []string{unitName + ".d"}
	if at := strings.Index(base, "@"); at >= 0 {
		names = append(names, base[:at+1]+ext+".d")
		base = base[:at]
	}
	for i := len(base) - 2; i > 0; i-- {
		if base[i] == '-' {
			names = append(names, base[:i+1]+ext+".d")
		}
	}
	if ext != "" {
		names = append(names, strings.TrimPrefix(ext, ".")+".d")
	}
	return names
}

// systemdUnitDirectories is the managed directory and, when it is the
// standard one, every other system unit directory systemd searches.
func systemdUnitDirectories(systemdDir string) []string {
	clean := filepath.Clean(systemdDir)
	parent := filepath.Dir(clean)
	grandparent := filepath.Dir(parent)
	if filepath.Base(clean) != "system" || filepath.Base(parent) != "systemd" || filepath.Base(grandparent) != "etc" {
		return []string{clean}
	}
	root := filepath.Dir(grandparent)
	return []string{
		filepath.Join(root, "etc", "systemd", "system.control"),
		filepath.Join(root, "run", "systemd", "system.control"),
		filepath.Join(root, "run", "systemd", "transient"),
		filepath.Join(root, "run", "systemd", "generator.early"),
		clean,
		filepath.Join(root, "etc", "systemd", "system.attached"),
		filepath.Join(root, "run", "systemd", "system"),
		filepath.Join(root, "run", "systemd", "system.attached"),
		filepath.Join(root, "run", "systemd", "generator"),
		filepath.Join(root, "usr", "local", "lib", "systemd", "system"),
		filepath.Join(root, "usr", "lib", "systemd", "system"),
		filepath.Join(root, "lib", "systemd", "system"),
		filepath.Join(root, "run", "systemd", "generator.late"),
	}
}

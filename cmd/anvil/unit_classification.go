package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type anvilUnitKind uint8

const (
	unknownUnit anvilUnitKind = iota
	nodeUnit
	nonNodeUnit
)

type classifiedAnvilUnit struct {
	kind    anvilUnitKind
	command execCommand
}

// classifyAnvilUnit reads the fragment and its drop-ins without relying on
// the manager's last reload. Unknown units remain candidates for remediation.
func classifyAnvilUnit(systemdDir, name, fragment string) (classifiedAnvilUnit, error) {
	raw, err := os.ReadFile(fragment)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return classifiedAnvilUnit{}, err
	}
	dropIns, err := unitDropIns(systemdDir, name+".service", fragment)
	if err != nil {
		return classifiedAnvilUnit{}, err
	}
	var unit unitLaunch
	unit.apply(raw)
	for _, path := range dropIns {
		raw, err := os.ReadFile(path)
		if err != nil {
			return classifiedAnvilUnit{}, err
		}
		unit.apply(raw)
	}

	if len(unit.starts) != 1 {
		return classifiedAnvilUnit{}, nil
	}
	start := unit.starts[0]
	if command, ok := anvilExecStartCommand(start); ok {
		return classifiedAnvilUnit{kind: nodeUnit, command: command}, nil
	}
	if unit.user == "anvil" || strings.ContainsAny(unit.user, "\"'%$\\ \t") || !clearlyNonNodeCommand(start) {
		return classifiedAnvilUnit{}, nil
	}
	return classifiedAnvilUnit{kind: nonNodeUnit}, nil
}

func clearlyNonNodeCommand(start string) bool {
	if strings.Contains(strings.ToLower(start), "anvil") || strings.ContainsAny(start, "%$\\;") {
		return false
	}
	program := strings.Fields(start)[0]
	if !filepath.IsAbs(program) || strings.ContainsAny(program, "\"'") || launcherProgram(program) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(program)
	return err != nil || (!strings.Contains(strings.ToLower(resolved), "anvil") && !launcherProgram(resolved))
}

func launcherProgram(path string) bool {
	switch filepath.Base(path) {
	case "env", "sh", "bash", "dash", "ash", "ksh", "zsh", "fish":
		return true
	}
	return false
}

func unitDropIns(systemdDir, unitName, fragment string) ([]string, error) {
	dirs := systemdUnitDirectories(systemdDir)
	if dir := filepath.Dir(fragment); !slices.Contains(dirs, dir) {
		dirs = append(dirs, dir)
	}
	byName := make(map[string]string)
	for _, dirName := range unitDropInDirNames(unitName) {
		for _, dir := range dirs {
			path := filepath.Join(dir, dirName)
			names, err := listDropInDir(path)
			if err != nil {
				return nil, err
			}
			for _, name := range names {
				if _, found := byName[name]; !found {
					byName[name] = filepath.Join(path, name)
				}
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	paths := make([]string, 0, len(names))
	for _, name := range names {
		paths = append(paths, byName[name])
	}
	return paths, nil
}

type unitLaunch struct {
	starts []string
	user   string
}

func (unit *unitLaunch) apply(raw []byte) {
	inService := false
	var continued strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if part, more := strings.CutSuffix(line, "\\"); more {
			continued.WriteString(part)
			continued.WriteByte(' ')
			continue
		}
		if continued.Len() > 0 {
			continued.WriteString(line)
			line = continued.String()
			continued.Reset()
		}
		if strings.HasPrefix(line, "[") {
			inService = line == "[Service]"
			continue
		}
		if !inService {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "ExecStart":
			if value == "" {
				unit.starts = nil
			} else {
				unit.starts = append(unit.starts, value)
			}
		case "User":
			unit.user = value
		}
	}
}

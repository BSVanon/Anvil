package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// anvilExecStartProgram accepts the plain absolute program shape emitted by
// deploy, independent of the selected install directory.
func anvilExecStartProgram(content string) (string, bool) {
	values := unitValues([]byte(content), "ExecStart=")
	if len(values) != 1 {
		return "", false
	}
	command, ok := anvilExecStartCommand(values[0])
	return command.path, ok
}

func anvilExecStartCommand(value string) (execCommand, bool) {
	command, ok := parseExecCommand(value)
	if !ok || filepath.Clean(command.path) != command.path || filepath.Base(command.path) != "anvil" {
		return execCommand{}, false
	}
	return command, true
}

// ensurePrivateTmpIn backfills the directive emitted since v3.0.1. It changes
// the unit file only; daemon-reload and the next restart are owned by callers.
func ensurePrivateTmpIn(systemdDir string) int {
	entries, err := os.ReadDir(systemdDir)
	if err != nil {
		return 0
	}
	modified := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "anvil-") || !strings.HasSuffix(name, ".service") {
			continue
		}
		unitPath := filepath.Join(systemdDir, name)
		raw, err := os.ReadFile(unitPath)
		if err != nil {
			continue
		}
		content := string(raw)
		if _, ok := anvilExecStartProgram(content); !ok {
			continue
		}
		privateTmp := unitValues(raw, "PrivateTmp=")
		if len(privateTmp) != 0 {
			continue
		}
		if strings.Count(content, "[Install]") != 1 {
			continue
		}
		updated := strings.Replace(content, "[Install]", "PrivateTmp=true\n\n[Install]", 1)
		if err := atomicReplaceBytes(unitPath, []byte(updated), 0644, nil); err != nil {
			fmt.Printf("    WARNING: replace unit %s: %v\n", unitPath, err)
			continue
		}
		modified++
	}
	return modified
}

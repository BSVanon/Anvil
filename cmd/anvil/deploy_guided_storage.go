package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/storage"
)

// guidedDiskFree answers the free bytes of the filesystem holding a path; a
// variable so tests can give the storage questions a fixed disk.
var guidedDiskFree = storage.DiskFree

// askGuidedStorage asks whether this server rents out storage and, if so, how
// much disk storage may use, and adds the answers to the install's settings
// as storage.enabled and storage.max_bytes. It asks nothing on an unattended
// install, or when --set (or ANVIL_SET) already names a storage key: those
// installs set storage with --set, which is checked against the disk the
// same way. A size over the free disk plus what storage already holds there
// is refused and asked again.
func askGuidedStorage(deps guidedDeps, options deployOptions) (deployOptions, error) {
	if deps.unattended() || setsStorageKey(options.setAssignments) {
		return options, nil
	}
	answer, err := readLine(deps.in, deps.out, "\n  Rent out storage on this server? Files are kept until they expire, then deleted. [y/N]: ")
	if err != nil {
		return options, err
	}
	if answer = strings.ToLower(answer); answer != "y" && answer != "yes" {
		return options, nil
	}
	opts := storage.Options{
		Dir: filepath.Join(nodeDataDir(options.dataBase, "a"), storage.DirName), Enabled: true, FreeBytes: guidedDiskFree,
	}
	free, err := opts.FreeDisk()
	if err != nil {
		return options, fmt.Errorf("storage: free disk space is unavailable: %w", err)
	}
	suggested := free / 2
	if suggested < 1 {
		fmt.Fprintln(deps.out, "  This server has no free disk for storage; storage stays off.")
		return options, nil
	}
	fmt.Fprintf(deps.out, "  How much disk may storage use? This server has %s free. Suggested: %s.\n",
		storage.FormatBytes(free), storage.FormatBytes(suggested))
	for {
		text, err := readLine(deps.in, deps.out, fmt.Sprintf("  Storage size [%s]: ", storage.FormatBytes(suggested)))
		if err != nil {
			return options, err
		}
		size := suggested
		if text != "" {
			if size, err = storage.ParseBytes(text); err != nil {
				fmt.Fprintf(deps.out, "  %v\n", err)
				continue
			}
		}
		opts.MaxBytes = size
		if err := storage.CheckCap(opts); err != nil {
			fmt.Fprintf(deps.out, "  %v\n", err)
			continue
		}
		fmt.Fprintf(deps.out, "  Storage may use %s.\n", storage.FormatBytes(size))
		options.setAssignments = append(options.setAssignments,
			"storage.enabled=true", "storage.max_bytes="+strconv.FormatInt(size, 10))
		return options, nil
	}
}

// setsStorageKey reports whether the install's settings already name a
// storage key.
func setsStorageKey(assignments []string) bool {
	for _, text := range assignments {
		if strings.HasPrefix(strings.TrimSpace(text), "storage.") {
			return true
		}
	}
	return false
}

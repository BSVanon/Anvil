package main

import (
	"fmt"
	"os"
)

// deployLinkedFiles are the files with several hard links that deploy's
// ownership walk left as they are in this run.
var deployLinkedFiles []string

func noteLinkedFiles(left []string) { deployLinkedFiles = append(deployLinkedFiles, left...) }

// noteNewLinkedFiles notes the files of left that this run has not noted yet
// and returns them. The preflight walks each data subdirectory and the plan
// walks the whole data directory again, so a file under a subdirectory is
// seen twice and must be named once.
func noteNewLinkedFiles(left []string) []string {
	seen := make(map[string]bool, len(deployLinkedFiles))
	for _, path := range deployLinkedFiles {
		seen[path] = true
	}
	var fresh []string
	for _, path := range left {
		if !seen[path] {
			seen[path] = true
			fresh = append(fresh, path)
		}
	}
	noteLinkedFiles(fresh)
	return fresh
}

// reportLinkedFiles names the files the ownership walk left alone, at most
// ten, on standard error.
func reportLinkedFiles(left []string) {
	for i, path := range left {
		if i == 10 {
			fmt.Fprintf(os.Stderr, "  warning: %d more files with several hard links were left as they are\n", len(left)-i)
			break
		}
		fmt.Fprintf(os.Stderr, "  warning: %s has several hard links and was left as it is; check where the other links lead, then change its owner by hand\n", path)
	}
}

// reportDeployLinkedFiles prints every file noted since the run began. The
// guided install captures deploy's output and drops it on success, so it
// calls this once the install has succeeded.
func reportDeployLinkedFiles() {
	reportLinkedFiles(deployLinkedFiles)
	deployLinkedFiles = nil
}

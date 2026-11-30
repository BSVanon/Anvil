package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// daemonStartupSource returns main.go followed by the source file of each
// nodeRuntime phase, in the order runNode calls them. Tests that check the
// textual order of start-up calls read this instead of main.go alone, so the
// order they check is the order the daemon runs.
func daemonStartupSource(t *testing.T) string {
	t.Helper()
	mainSrc, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	defs := map[string]string{}
	defRe := regexp.MustCompile(`(?m)^func \(rt \*nodeRuntime\) (\w+)\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range defRe.FindAllStringSubmatch(string(src), -1) {
			defs[m[1]] = string(src)
		}
	}
	var b strings.Builder
	b.Write(mainSrc)
	calls := regexp.MustCompile(`(?m)^\s+rt\.(\w+)\(\)`).FindAllStringSubmatch(string(mainSrc), -1)
	if len(calls) == 0 {
		t.Fatal("runNode calls no nodeRuntime phases")
	}
	for _, c := range calls {
		src, ok := defs[c[1]]
		if !ok {
			t.Fatalf("no source file defines nodeRuntime.%s", c[1])
		}
		b.WriteString(src)
	}
	return b.String()
}

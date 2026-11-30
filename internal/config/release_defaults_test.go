package config

import (
	"os"
	"strings"
	"testing"
)

func TestInstallerSeedMatchesDefaultMeshSeed(t *testing.T) {
	data, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "SEED_PEER=\"${ANVIL_SEED:-"
	const suffix = "}\""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) && strings.HasSuffix(line, suffix) {
			if got := strings.TrimSuffix(strings.TrimPrefix(line, prefix), suffix); got != DefaultMeshSeed {
				t.Fatalf("installer seed = %q, DefaultMeshSeed = %q", got, DefaultMeshSeed)
			}
			return
		}
	}
	t.Fatalf("installer default seed literal not found")
}

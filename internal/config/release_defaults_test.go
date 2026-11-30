package config

import (
	"os"
	"strings"
	"testing"
)

func TestInstallerHoldsNoMeshSeedLiteral(t *testing.T) {
	data, err := os.ReadFile("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "wss://") {
		t.Fatal("install.sh must not hold a mesh seed; guided Go uses DefaultMeshSeed")
	}
}

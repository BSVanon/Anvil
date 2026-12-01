package differential

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRejectsTrailingDataAndDuplicateMembers(t *testing.T) {
	tests := map[string]string{
		"trailing":  `{"schema":1,"pair":"x","admission_fields":[],"records":[],"cases":[]} {}`,
		"duplicate": `{"schema":1,"pair":"x","admission_fields":[],"records":[],"cases":[{"id":"x","id":"y"}]}`,
	}
	for name, document := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "vector.json"), []byte(document), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(dir); err == nil {
				t.Fatal("Load accepted an ambiguous vector document")
			}
		})
	}
}

package v3engine

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeclaredRefusalLogCodes(t *testing.T) {
	const (
		file    = "tm_private_file.json"
		manager = "tm_private_manager"
	)
	tests := []struct {
		code    string
		prepare func(string) error
	}{
		{"name_mismatch", func(path string) error {
			return os.WriteFile(path, declarationBytes(manager, "ls_private_service"), 0o640)
		}},
		{"unsafe_file", func(path string) error {
			return os.Symlink(manager, path)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.code, func(t *testing.T) {
			dir := t.TempDir()
			if err := tc.prepare(filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			cfg := Config{DeclaredDir: dir, BuiltinTopics: []string{}}
			if err := addConfiguredTopics(&cfg, logger, nil, nil); err != nil {
				t.Fatal(err)
			}
			want := "level=WARN msg=\"declared topic refused\" code=" + tc.code + "\n"
			if logged := logs.String(); !strings.HasSuffix(logged, want) ||
				strings.Contains(logged, file) || strings.Contains(logged, manager) {
				t.Fatalf("log = %q, want %q with private declaration details omitted", logged, want)
			}
		})
	}
}

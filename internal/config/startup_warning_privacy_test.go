package config

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

func TestStartupOverlayWarningPrivacy(t *testing.T) {
	t.Run("read", func(t *testing.T) {
		path := writeSettingsFixture(t, "", "")
		cfg, valid, err := LoadWithOverlayReader(path, func(overlayPath string) ([]byte, error) {
			return nil, &fs.PathError{Op: "private-read-error", Path: overlayPath, Err: fs.ErrPermission}
		})
		if err != nil || valid {
			t.Fatalf("fallback = %v, %v", valid, err)
		}
		got := strings.Join(cfg.Warnings, "\n")
		if !strings.Contains(got, "ignored unreadable settings.toml (error_class=permission)") ||
			strings.Contains(got, "/settings.toml") || strings.Contains(got, "private-read-error") {
			t.Fatalf("warnings = %q", got)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		path := writeSettingsFixture(t, "[content]\nserve = \"off\"\n", "[content]\nserve = \"/private/content-value\"\n")
		cfg, err := Load(path)
		if err != nil || cfg.Content.Serve != "off" {
			t.Fatalf("fallback = %v, %v", cfg, err)
		}
		got := strings.Join(cfg.Warnings, "\n")
		if !strings.Contains(got, "content.serve") || !strings.Contains(got, "error_class=") || strings.Contains(got, "/private/content-value") {
			t.Fatalf("warnings = %q", got)
		}
	})
	t.Run("net", func(t *testing.T) {
		path := writeSettingsFixture(t, "", "[net]\nproxy_mode = \"/private/mode-value\"\n")
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(cfg.Warnings, "\n")
		if !cfg.Net.ProxyUnusable || !strings.Contains(got, "off, onion or all") || strings.Contains(got, "/private/mode-value") {
			t.Fatalf("proxy unusable = %v, warnings = %q", cfg.Net.ProxyUnusable, got)
		}
	})
	t.Run("net base equally strict", func(t *testing.T) {
		var cfg Config
		cfg.Net.ProxyMode = "all"
		keepOverlayNet(&cfg, []byte("[net]\nproxy_mode = \"/private/mode-value\"\n"))
		got := strings.Join(cfg.Warnings, "\n")
		if cfg.Net.ProxyUnusable || !strings.Contains(got, "base's net settings apply") || strings.Contains(got, "/private/mode-value") {
			t.Fatalf("proxy unusable = %v, warnings = %q", cfg.Net.ProxyUnusable, got)
		}
	})
	t.Run("raw overlay error", func(t *testing.T) {
		got := invalidOverlayWarning([]byte("[content]\nserve = false\n"), errors.New("raw /private/overlay error"))
		if strings.Contains(got, "/private/overlay") || !strings.Contains(got, "content.serve") {
			t.Fatalf("warning = %q", got)
		}
	})
}

func TestStartupOverlayKeyPrivacy(t *testing.T) {
	for _, tc := range []struct{ name, overlay, want string }{
		{"multiline", "[content]\nserve = \"\"\"\n/private/folder = sample\n", "parse settings overlay failed at line "},
		{"quoted", "\"/private/folder\" = true\n", "unknown config key at TOML entry 1"},
		{"unknown net", "[net]\n\"/private/folder\" = true\n", "unknown key(s) at sorted [net] entries [1]"},
		{"root only", "[node]\ndata_dir = \"/private/folder\"\n", "node.data_dir is root-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFixture(t, "", tc.overlay)
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(cfg.Warnings, "\n")
			if !strings.Contains(got, tc.want) || strings.Contains(got, "/private/folder") || strings.Contains(got, "sample") {
				t.Fatalf("warnings = %q, want %q without input text", got, tc.want)
			}
		})
	}
}

func TestStartupAllowedPeerWarningPrivacy(t *testing.T) {
	key := "02" + strings.Repeat("ff", 32)
	cfg, err := Parse([]byte("[mesh]\nallowed_peers = [\"" + key + "\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(cfg.Warnings, "\n")
	if !strings.Contains(got, "mesh.allowed_peers: entry 1") || strings.Contains(got, key) {
		t.Fatalf("warnings = %q", got)
	}
}

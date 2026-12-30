package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/headers"
)

func TestLogLeakStartupReasons(t *testing.T) {
	const markerFailure = "node data directory network check failed"
	const configFailure = "node config load failed"
	const badMode = "private_config_value"
	for _, tc := range []struct {
		name, message, reason, private string
		setup                          func(*testing.T, *bootNode, string) string
	}{
		{"empty marker", markerFailure, chainnet.ErrDataDirMarker.Error(), "", func(t *testing.T, node *bootNode, cfg string) string {
			if err := os.WriteFile(filepath.Join(node.dataDir, chainnet.MarkerFile), nil, 0600); err != nil {
				t.Fatal(err)
			}
			return cfg
		}},
		{"unreadable marker", markerFailure, chainnet.ErrDataDirMarker.Error(), "", func(t *testing.T, node *bootNode, cfg string) string {
			path := filepath.Join(node.dataDir, chainnet.MarkerFile)
			var err error
			if os.Geteuid() == 0 {
				// Root can read mode 0000, but it cannot follow a link cycle.
				err = os.Symlink(chainnet.MarkerFile, path)
			} else {
				err = os.WriteFile(path, []byte("testnet\n"), 0000)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(path); err == nil {
				t.Fatal("marker is readable")
			}
			return cfg
		}},
		{"data directory mismatch", "node data directory belongs to another network", chainnet.ErrDataDirNetwork.Error(), "", func(t *testing.T, node *bootNode, cfg string) string {
			if err := os.WriteFile(filepath.Join(node.dataDir, chainnet.MarkerFile), []byte("testnet\n"), 0600); err != nil {
				t.Fatal(err)
			}
			return cfg
		}},
		{"header network mismatch", "header store open failed", headers.ErrWrongNetwork.Error(), "", func(t *testing.T, node *bootNode, cfg string) string {
			store, err := headers.NewStoreForNetwork(filepath.Join(node.dataDir, "headers"), chainnet.Testnet)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			return cfg
		}},
		{"unknown network", configFailure, chainnet.ErrUnknownNetwork.Error(), "mainnett", func(t *testing.T, _ *bootNode, cfg string) string {
			return setOrInsertConfigValue(t, cfg, "bsv", "network", `"mainnett"`)
		}},
		{"config error with value", configFailure, "", badMode, func(t *testing.T, _ *bootNode, cfg string) string {
			return replaceConfigValue(t, cfg, "net", "proxy_mode", strconv.Quote(badMode))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newBootNode(t, "startup", "")
			configureReviewBootNode(t, node, func(cfg string) string { return tc.setup(t, node, cfg) })
			out := runStartupReasonCommand(t, node)
			start := strings.Index(out, tc.message)
			if start < 0 {
				t.Fatalf("missing fatal diagnostic %q:\n%s", tc.message, out)
			}
			line, _, _ := strings.Cut(out[start:], "\n")
			if !strings.Contains(line, "error_class=") || strings.Contains(line, node.dataDir) ||
				strings.Contains(line, node.configPath) || (tc.private != "" && strings.Contains(line, tc.private)) {
				t.Fatalf("unsafe or unclassified fatal diagnostic %q", line)
			}
			if tc.reason != "" {
				if !strings.Contains(line, "reason="+strconv.Quote(tc.reason)) {
					t.Errorf("missing fixed reason %q in %s", tc.reason, line)
				}
				if strings.Contains(line, "anvil doctor") {
					t.Errorf("unexpected doctor guidance in %s", line)
				}
				return
			}
			if strings.Contains(line, "reason=") || !strings.Contains(line, "Run anvil doctor with the same -config") {
				t.Errorf("missing doctor guidance or unexpected reason in %s", line)
			}
			for _, command := range []string{"overlay-migrate", "prune-ads"} {
				out := runStartupReasonCommand(t, node, command)
				if !strings.Contains(out, "Run anvil doctor with the same -config") ||
					!strings.Contains(out, "error_class=") || strings.Contains(out, badMode) ||
					strings.Contains(out, node.configPath) || strings.Contains(out, "reason=") {
					t.Errorf("%s did not print safe doctor guidance:\n%s", command, out)
				}
			}
			if out := runStartupReasonCommand(t, node, "doctor"); !strings.Contains(out, "net.proxy_mode "+strconv.Quote(badMode)+": must be") {
				t.Errorf("doctor omitted the full config error:\n%s", out)
			}
		})
	}
}

func runStartupReasonCommand(t *testing.T, node *bootNode, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestStartupReasonProcess$", "--"}, args...)...)
	cmd.Env = append(environmentWithout("ANVIL_TEST_STARTUP_REASON_CONFIG", "ANVIL_IDENTITY_WIF"),
		"ANVIL_TEST_STARTUP_REASON_CONFIG="+node.configPath, "ANVIL_IDENTITY_WIF="+node.wif)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("%v expected exit 1, got %v:\n%s", args, err, out)
	}
	return string(out)
}

func TestStartupReasonProcess(t *testing.T) {
	path := os.Getenv("ANVIL_TEST_STARTUP_REASON_CONFIG")
	if path == "" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		t.Fatal("missing subprocess argument separator")
	}
	os.Args = append(append([]string{os.Args[0]}, os.Args[separator+1:]...), "-config", path)
	main()
	t.Fatalf("unexpected return from %v", os.Args[1:])
}

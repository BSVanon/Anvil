package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const deployHealthDeadline = 12 * time.Second

func healthCheck(statusURL string, overall time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), overall)
	defer cancel()
	deadline, _ := ctx.Deadline()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		requestTimeout := minDuration(3*time.Second, remaining)
		client := http.Client{Timeout: requestTimeout}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
		if err == nil {
			resp, getErr := client.Do(req)
			if getErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					fmt.Printf("  ✓ %s responding\n", statusURL)
					return true
				}
			}
		}
		pause := minDuration(2*time.Second, time.Until(deadline))
		if pause <= 0 {
			break
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	fmt.Printf("  ✗ %s not responding before the %s health deadline\n", statusURL, overall)
	return false
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func statusURLForListen(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/status", nil
}

type deployHostOperations struct {
	assertRoot     func()
	ensureUser     func(string, bool)
	installBinary  func(string, string, []string)
	unitPath       func(string) string
	chownRecursive func(string, string) error
	chown          func(string, string)
	run            func(string, ...string) error
}

var deployHost = deployHostOperations{
	assertRoot: assertRoot,
	ensureUser: ensureUser,
	installBinary: func(src, dst string, nodes []string) {
		stopServices(nodes)
		copyFile(src, dst, 0755)
		_ = os.Remove("/usr/local/bin/anvil")
		_ = os.Symlink(dst, "/usr/local/bin/anvil")
	},
	unitPath: func(service string) string {
		return filepath.Join("/etc/systemd/system", service+".service")
	},
	chownRecursive: chownRecursive,
	chown:          chown,
	run:            run,
}

// ── Helpers ──

func parseNodeList(s string) []string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "a":
		return []string{"a"}
	case "b":
		return []string{"b"}
	case "ab", "both":
		return []string{"a", "b"}
	}
	return nil
}

func nodeDataDir(base, node string) string {
	if node == "a" {
		return filepath.Join(base, "anvil")
	}
	return filepath.Join(base, "anvil-b")
}

func serviceName(node string) string { return "anvil-" + node }

func apiPort(node string) string {
	if node == "b" {
		return "9334"
	}
	return "9333"
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func assertRoot() {
	assertRootFor("anvil deploy")
}

func assertRootFor(command string) {
	if err := requireRoot(command, effectiveUID()); err != nil {
		fatal(err.Error())
	}
}

var effectiveUID = os.Geteuid

func requireRoot(command string, euid int) error {
	if euid == 0 {
		return nil
	}
	return fmt.Errorf("%s requires root (use sudo)", command)
}

func stopServices(nodes []string) {
	for _, n := range nodes {
		_ = exec.Command("systemctl", "stop", serviceName(n)).Run() // ignore errors
	}
	time.Sleep(2 * time.Second) // wait for processes to exit
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// copyFile copies src to dst atomically. Writes to <dst>.new first, then
// renames over dst. Safe to call while the existing dst binary is
// currently executed by one or more processes — Linux's ETXTBSY only
// applies to writes that truncate-and-open a running binary, not to a
// rename-over operation. This lets `anvil deploy` replace the binary
// without having to stop every service first (and without failing on
// services it doesn't know about, like legacy unit names).
func copyFile(src, dst string, perm os.FileMode) {
	if err := atomicCopyFile(src, dst, perm); err != nil {
		fatal(err.Error())
	}
}

func atomicCopyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source binary: %w", err)
	}
	defer in.Close()

	staging := dst + ".new"
	_ = os.Remove(staging) // clean up any prior failed attempt
	out, err := os.OpenFile(staging, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create staging binary: %w", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(staging)
		return fmt.Errorf("write staging binary: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(staging)
		return fmt.Errorf("close staging binary: %w", err)
	}
	if err := os.Rename(staging, dst); err != nil {
		_ = os.Remove(staging)
		return fmt.Errorf("atomic rename staging over dst: %w", err)
	}
	return nil
}

func chownRecursive(path, username string) error {
	return chownRecursiveWithRunner(path, username, func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	})
}

func chownRecursiveWithRunner(path, username string, runner func(string, ...string) error) error {
	if err := runner("chown", "-R", username+":"+username, path); err != nil {
		return errors.New("set data directory ownership")
	}
	return nil
}

func chown(path, username string) {
	_ = exec.Command("chown", username+":"+username, path).Run()
}

func generateWIF() (wif string, identityPub string) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		fatal("failed to generate private key: " + err.Error())
	}
	return key.Wif(), hex.EncodeToString(key.PubKey().Compressed())
}

func autoNodeName(node, configDir string) string {
	// Try to read identity pubkey from the env file
	envFile := filepath.Join(configDir, fmt.Sprintf("node-%s.env", node))
	data, err := os.ReadFile(envFile)
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "ANVIL_IDENTITY_WIF=") {
				wif := strings.TrimPrefix(line, "ANVIL_IDENTITY_WIF=")
				if key, err := ec.PrivateKeyFromWif(wif); err == nil {
					pubHex := hex.EncodeToString(key.PubKey().Compressed())
					if len(pubHex) >= 8 {
						return fmt.Sprintf("anvil-%s", pubHex[:8])
					}
				}
			}
		}
	}
	// Fallback: hostname
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "anvil-node"
}

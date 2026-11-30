package main

import (
	"context"
	"encoding/hex"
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

func healthCheck(port string) bool {
	url := fmt.Sprintf("http://127.0.0.1:%s/status", port)
	for attempt := 0; attempt < 6; attempt++ {
		resp, err := http.Get(url)
		if err == nil && resp.StatusCode == 200 {
			_ = resp.Body.Close()
			fmt.Printf("  ✓ :%s responding\n", port)
			return true
		}
		time.Sleep(2 * time.Second)
	}
	fmt.Printf("  ✗ :%s not responding after 12s\n", port)
	return false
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
	if err := requireRoot(command, os.Geteuid()); err != nil {
		fatal(err.Error())
	}
}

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

func run(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("  warning: %s %v: %v\n", name, args, err)
	}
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

func chownRecursive(path, username string) {
	_ = exec.Command("chown", "-R", username+":"+username, path).Run()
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

func detectPublicIP() string {
	services := []string{
		"https://ifconfig.me/ip",
		"https://api.ipify.org",
		"https://icanhazip.com",
	}
	// Force IPv4 — dual-stack VPSes return IPv6 by default, which breaks
	// browser access and Explorer redirects for most users.
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	for _, url := range services {
		resp, err := client.Get(url)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		ip := strings.TrimSpace(string(body))
		if isValidPublicIPv4(ip) {
			return ip
		}
	}
	return ""
}

// isValidPublicIPv4 checks that a string is a valid, publicly routable IPv4 address.
// Rejects IPv6, private ranges, loopback, link-local, and garbage.
func isValidPublicIPv4(ip string) bool {
	if ip == "" || strings.Contains(ip, ":") || strings.Contains(ip, "<") {
		return false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		return false
	}
	// Reject non-public ranges
	if parsed.IsLoopback() || parsed.IsPrivate() || parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast() || parsed.IsUnspecified() {
		return false
	}
	return true
}

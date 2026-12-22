package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
)

func TestIdleDoctorJSONBaseRequests(t *testing.T) {
	for _, state := range []string{"wallet-disabled", "no-journal", "empty-journal"} {
		t.Run(state, func(t *testing.T) {
			var requests lockedBuffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintln(&requests, r.Method, r.URL.RequestURI())
				_, _ = fmt.Fprintln(w, `{"sidecars":[],"results":[]}`)
			}))
			defer server.Close()
			dir := t.TempDir()
			wif := guidedTestWIF
			var journal string
			switch state {
			case "wallet-disabled":
				wif = ""
				journal = "damaged journal"
			case "empty-journal":
				journal = `{"version":1,"entries":[]}`
			}
			if journal != "" {
				if err := os.WriteFile(filepath.Join(dir, "nodepost.json"), []byte(journal), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("ANVIL_IDENTITY_WIF", wif)
			path := filepath.Join(dir, "anvil.toml")
			body := fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = 'fixture-token'\n", dir, server.Listener.Addr().String())
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			out := captureStdout(t, func() { cmdDoctor([]string{"--json", "-config", path}) })
			if got := requests.String(); got != "GET /admin/sidecars\n" || out != "{\"warnings\":null}\n" {
				t.Fatalf("doctor requests = %q, output = %q", got, out)
			}
		})
	}
}

func TestNodePostDaemonStartupTakesDataDirLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := nodepost.LockDataDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	// If startup bypasses the held lock, stop it before it can open a store.
	if err := os.WriteFile(filepath.Join(dir, "headers"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "anvil.toml")
	body := fmt.Sprintf("[node]\ndata_dir = %q\n[net]\nproxy = 'socks5h://127.0.0.1:1'\nproxy_mode = 'all'\n", dir)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "ANVIL_TEST_RUN_MAIN=1", "ANVIL_TEST_CONFIG="+path, "ANVIL_IDENTITY_WIF="+guidedTestWIF)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "FATAL: "+nodepost.ErrDaemonRunning.Error()+"\n") {
		t.Fatalf("daemon did not stop at the data-dir lock: %v\n%s", err, out)
	}
}

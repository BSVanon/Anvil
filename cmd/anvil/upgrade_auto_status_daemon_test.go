package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
)

func TestUpgradeAutoStatusJSONUsesDaemonAdviceForPrivateState(t *testing.T) {
	deps, release, _ := automaticTestDeps(t)
	migrateDoctorTestUpdatePolicy(t, deps)
	if result := automaticPolicyRun(nil, deps); result.Result != "waiting" {
		t.Fatalf("policy run = %+v, want waiting", result)
	}
	if err := os.Chmod(deps.paths.statePath, 0600); err != nil {
		t.Fatal(err)
	}
	// Model the daemon's denied state read with a path that fails under
	// the test UID too. Both views use the same observation and policy.
	daemon := deps
	daemon.paths.statePath = filepath.Join(deps.paths.statePath, "unreadable")
	daemon.paths.nodeDataDir = filepath.Join(deps.scope.Path, "data")
	srv := api.NewServer(api.ServerConfig{
		AuthToken: "test-token",
		Admin: api.AdminConfig{UpgradeStatus: func() (any, error) {
			status, err := automaticUpdateStatus(daemon)
			status.Advice = automaticStatusAdvice(daemon, status)
			return status, err
		}},
	})
	t.Cleanup(srv.Close)
	admin := adminRouteValue(t, srv, "test-token", "/admin/upgrade").(map[string]any)
	if admin["advice"] != "run: sudo anvil upgrade" {
		t.Fatalf("daemon advice = %v for %s", admin["advice"], release.Target.tag)
	}
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	listen := strings.TrimPrefix(server.URL, "http://")
	configPath := filepath.Join(deps.scope.Path, "node-a.toml")
	raw := fmt.Sprintf("[node]\napi_listen = %q\n[api]\nauth_token = %q\n", listen, "test-token")
	if err := os.WriteFile(configPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	status := func() map[string]any {
		return cliJSONValue(t, func() { cmdUpgradeAuto([]string{"status", "--json"}) }).(map[string]any)
	}
	if got := status()["advice"]; got != admin["advice"] {
		t.Errorf("CLI advice with daemon = %v, want %v", got, admin["advice"])
	}
	server.Close()
	if got := status()["advice"]; got != nil {
		t.Errorf("CLI advice with API offline = %v, want local advice omitted", got)
	}
}

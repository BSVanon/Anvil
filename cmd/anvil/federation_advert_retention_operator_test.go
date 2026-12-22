package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"golang.org/x/sys/unix"
)

func TestRetentionDoctorReportsRuntimeRefusal(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	f.state.Loaded = nil
	f.state.Refused = []operations.Refusal{{File: "tm_neutral.json", Code: "lookup_init_failed"}}
	var response struct{ Results []doctor.Result }
	if err := json.Unmarshal(f.admin(http.MethodGet, "/admin/doctor").Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var want []doctor.Result
	for _, result := range response.Results {
		if result.ID == doctor.DeclaredAdvertRetentionID {
			want = append(want, result)
		}
	}
	if len(want) != 1 || want[0].Fields["topic"] != "tm_neutral" || want[0].Fields["refusal_code"] != "lookup_init_failed" {
		t.Fatalf("missing runtime-only refusal in admin doctor: %+v", want)
	}

	server := httptest.NewServer(f.doctorServer())
	t.Cleanup(server.Close)
	node := newAcceptanceNode(t, "retention-doctor")
	node.rewriteConfig(t, func(raw string) string {
		raw = replaceConfigValue(t, raw, "node", "data_dir", `"`+f.root+`"`)
		raw = replaceConfigValue(t, raw, "node", "api_listen", `"`+strings.TrimPrefix(server.URL, "http://")+`"`)
		return setOrInsertConfigValue(t, raw, "api", "auth_token", `"retention-token"`)
	})
	t.Run("text", func(t *testing.T) {
		out := runRetentionHelper(t, "doctor", node.configPath)
		if !strings.Contains(out, "declared topic tm_neutral advertisements retained (lookup_init_failed)") {
			t.Errorf("text doctor did not report the operator refusal\n%.1800s", out)
		}
	})
	t.Run("json", func(t *testing.T) {
		out := runRetentionHelper(t, "doctor-json", node.configPath)
		var got struct {
			Rows []doctor.Result `json:"advertisement_retention"`
		}
		wantJSON, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("decode compact doctor JSON: %v\n%.800s", err, out)
		}
		gotJSON, err := json.Marshal(got.Rows)
		if err != nil || string(gotJSON) != string(wantJSON) {
			t.Errorf("got %s (%v), want %s", gotJSON, err, wantJSON)
		}
	})
}

func TestRetentionUnsafeLockDoesNotBlockBoot(t *testing.T) {
	for _, mode := range []string{"fifo", "symlink"} {
		t.Run(mode, func(t *testing.T) { runRetentionHelper(t, mode, "") })
	}
}

func runRetentionHelper(t *testing.T, mode, config string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRetentionOperatorHelper$")
	cmd.Env = append(os.Environ(), "ANVIL_RETENTION_TEST_MODE="+mode, "ANVIL_RETENTION_TEST_CONFIG="+config)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("%s helper failed to return: %v", mode, ctx.Err())
	}
	if err != nil && mode != "doctor" {
		t.Fatalf("%s helper: %v\n%.1800s", mode, err, out)
	}
	return string(out)
}

func TestRetentionOperatorHelper(t *testing.T) {
	switch mode := os.Getenv("ANVIL_RETENTION_TEST_MODE"); mode {
	case "doctor", "doctor-json":
		args := []string{"--no-fix", "-config", os.Getenv("ANVIL_RETENTION_TEST_CONFIG")}
		if mode == "doctor-json" {
			args = append(args, "--json")
		}
		cmdDoctor(args)
		os.Exit(0)
	case "fifo", "symlink":
		f := newRetentionFixture(t, false)
		f.boot(0)
		f.mint(&advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_unused"})
		lock := f.recordPath() + ".lock"
		f.removeFile(lock)
		fifo := lock
		if mode == "symlink" {
			fifo = filepath.Join(f.root, "fifo")
		}
		if err := unix.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if mode == "symlink" {
			if err := os.Symlink(fifo, lock); err != nil {
				t.Fatal(err)
			}
		}
		f.boot(0)
		if f.bootErr == nil {
			t.Error("expected unsafe retention lock warning")
		}
		f.sync()
		if f.wallet.revokes != 0 {
			t.Errorf("unsafe lock allowed %d withdrawal builds", f.wallet.revokes)
		}
		var response struct{ Results []doctor.Result }
		if err := json.Unmarshal(f.admin(http.MethodGet, "/admin/doctor").Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for _, row := range response.Results {
			if row.ID == doctor.DeclaredAdvertRetentionID && row.Fields["refusal_code"] == "advert_retention_unavailable" {
				return
			}
		}
		t.Fatal("admin doctor did not report the unsafe lock")
	default:
		t.Skip("subprocess fixture")
	}
}

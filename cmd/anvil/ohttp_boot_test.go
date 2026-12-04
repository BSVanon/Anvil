package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/headers"
)

func TestCorruptOHTTPKeyDisablesGatewayWithoutStoppingStatusOrDoctor(t *testing.T) {
	dataDir := t.TempDir()
	keyDir := filepath.Join(dataDir, "ohttp")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "keys.json"), []byte("not a key file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Node.DataDir = dataDir
	cfg.OHTTP.Enabled = true
	cfg.OHTTP.PerMinute = 600
	cfg.OHTTP.KeyGraceMinutes = 1440
	cfg.OHTTP.MaxRequestBytes = config.OHTTPDefaultMaxRequestBytes
	cfg.OHTTP.MaxResponseBytes = config.OHTTPDefaultMaxResponseBytes
	cfg.OHTTP.MaxInFlight = 64
	cfg.OHTTP.SharedLimitFactor = 10

	var logs bytes.Buffer
	previousOutput, previousFlags := log.Writer(), log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})
	gateway, err := (&nodeRuntime{cfg: cfg}).openOHTTP()
	if err != nil || gateway != nil {
		t.Fatalf("open corrupt OHTTP key = gateway %v, error %v", gateway, err)
	}
	if strings.TrimSpace(logs.String()) != "OHTTP gateway disabled: key file is unreadable" {
		t.Fatalf("startup log = %q", logs.String())
	}

	headerStore, err := headers.NewTestStore(filepath.Join(dataDir, "status-headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { headerStore.Close() })
	srv := api.NewServer(api.ServerConfig{HeaderStore: headerStore})
	t.Cleanup(srv.Close)
	srv.SetOHTTP(nil, cfg.OHTTP.MaxRequestBytes, cfg.OHTTP.MaxResponseBytes, cfg.OHTTP.MaxInFlight, cfg.OHTTP.SharedLimitFactor)
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status with disabled corrupt OHTTP key = %d %s", response.Code, response.Body.String())
	}

	inputs := baseDoctorInputs(cfg)
	report := doctor.Collect(context.Background(), inputs)
	for _, result := range report.Results {
		if result.ID == "ohttp.key_unreadable" {
			if result.Status != doctor.StatusFail {
				t.Fatalf("doctor OHTTP key row = %+v", result)
			}
			return
		}
	}
	t.Fatal("doctor report omitted ohttp.key_unreadable")
}

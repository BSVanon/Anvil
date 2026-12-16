package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestStorageAndBoxOperatorTokenFromEnvFile(t *testing.T) {
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	wif := key.Wif()
	var wantToken string
	t.Run("expected token", func(t *testing.T) {
		t.Setenv("ANVIL_IDENTITY_WIF", wif)
		cfg, err := config.Load(configCLIBase(t, ""))
		if err != nil {
			t.Fatal(err)
		}
		wantToken = cfg.API.AuthToken
	})
	if wantToken == "" {
		t.Fatal("node config did not derive an operator token")
	}

	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/upload" {
			_, _ = w.Write([]byte(`{"received":true}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+wantToken {
			http.Error(w, "wrong operator token", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authenticated": true,
			"uploadURL":     "http://" + r.Host + "/upload",
		})
	}))
	t.Cleanup(node.Close)
	configPath := configCLIBase(t, fmt.Sprintf("api_listen = %q\n", strings.TrimPrefix(node.URL, "http://")))
	envPath := strings.TrimSuffix(configPath, filepath.Ext(configPath)) + ".env"
	if err := os.WriteFile(envPath, []byte("ANVIL_IDENTITY_WIF="+wif+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "upload.txt")
	if err := os.WriteFile(file, []byte("test upload"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Run("shared config loader", func(t *testing.T) {
		t.Setenv("ANVIL_IDENTITY_WIF", "")
		cfg, err := loadOperatorConfigCLI(configPath)
		if err != nil || cfg.API.AuthToken != wantToken {
			t.Fatalf("operator token did not resolve from env file (error %v)", err)
		}
	})
	for _, tc := range []struct {
		name string
		run  func([]string) (map[string]any, bool, error)
		args []string
		want string
	}{
		{"storage status", runStorage, []string{"status"}, "authenticated"},
		{"storage action", runStorage, []string{"blocklist"}, "authenticated"},
		{"storage put", runStorage, []string{"put", file, "-retention", "1"}, "received"},
		{"box list", runBox, []string{"list"}, "authenticated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANVIL_IDENTITY_WIF", "")
			value, _, err := tc.run(append(tc.args, "-config", configPath))
			if err != nil || value[tc.want] != true {
				t.Fatalf("operator request did not complete (error %v)", err)
			}
		})
	}
}

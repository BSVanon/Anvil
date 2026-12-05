package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/netguard"
)

type storagePutRoundTripper func(*http.Request) (*http.Response, error)

func (f storagePutRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestStoragePutCLIHashesAndUploadsFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "payload.bin")
	content := []byte("operator CLI upload bytes")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "anvil.toml")
	configBody := "[node]\napi_listen = \"127.0.0.1:9333\"\n[api]\nauth_token = \"test-token\"\n[bsv]\nnodes=[]\n[arc]\nenabled=false\n"
	if err := os.WriteFile(configPath, []byte(configBody), 0o600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(content)
	calls := 0
	netguard.SetRoundTripperForTest(t, storagePutRoundTripper(func(request *http.Request) (*http.Response, error) {
		calls++
		switch request.URL.Hostname() {
		case "127.0.0.1":
			var body map[string]any
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if request.URL.Path != "/admin/storage/upload" || body["fileSize"] != float64(len(content)) ||
				body["retentionPeriod"] != float64(90) || body["sha256"] != hex.EncodeToString(hash[:]) {
				t.Fatalf("admin upload request = %s %#v", request.URL, body)
			}
			return storageCLIResponse(http.StatusOK, `{"status":"success","uploadURL":"https://storage.invalid/put?token=opaque"}`), nil
		case "storage.invalid":
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			if request.Method != http.MethodPut || !strings.EqualFold(request.Header.Get("Content-Type"), "application/octet-stream") ||
				request.ContentLength != int64(len(content)) || string(body) != string(content) {
				t.Fatalf("PUT = %s length %d type %q body %q", request.Method, request.ContentLength, request.Header.Get("Content-Type"), body)
			}
			return storageCLIResponse(http.StatusOK, `{"status":"success"}`), nil
		default:
			t.Fatalf("unexpected request to %s", request.URL)
			return nil, nil
		}
	}))
	answer, asJSON, err := runStorage([]string{"put", path, "--retention", "90", "--json", "--config", configPath})
	if err != nil {
		t.Fatal(err)
	}
	if !asJSON || answer["status"] != "success" || answer["uhrpUrl"] == "" || calls != 2 {
		t.Fatalf("answer = %#v json=%v calls=%d", answer, asJSON, calls)
	}
}

func storageCLIResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestStoragePutCLIRequiresFileAndRetention(t *testing.T) {
	for _, args := range [][]string{{"put"}, {"put", "file"}, {"put", "file", "--retention", "0"}, {"put", "a", "b", "--retention", "1"}} {
		if _, _, err := runStorage(args); err == nil {
			t.Fatalf("runStorage(%v) succeeded", args)
		}
	}
}

func TestPrintStoragePutResult(t *testing.T) {
	var out bytes.Buffer
	printStorageResult(&out, map[string]any{"uhrpUrl": "uhrp://example", "size": float64(12)})
	if got := out.String(); got != "uploaded: uhrp://example\nsize:     12B (12 bytes)\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestConfigSetAcceptsStorageUploadWindow(t *testing.T) {
	path := configCLIBase(t, "")
	captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "storage.upload_window_minutes=90"})
	})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.UploadWindowMinutes != 90 {
		t.Fatalf("upload window = %d", cfg.Storage.UploadWindowMinutes)
	}
}

// `anvil config set` and `anvil deploy --set` take the storage price, 0
// included (the operator's subsidy), and refuse a negative one.
func TestConfigAndDeploySetStoragePrice(t *testing.T) {
	path := configCLIBase(t, "")
	captureStdout(t, func() {
		cmdConfig([]string{"set", "-config", path, "storage.price_per_gb_month_sats=0"})
	})
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Storage.PricePerGBMonthSats != 0 {
		t.Fatalf("price = %d, want 0", cfg.Storage.PricePerGBMonthSats)
	}
	if !expectCommandExit(t, func() {
		cmdConfig([]string{"set", "-config", path, "storage.price_per_gb_month_sats=-1"})
	}) {
		t.Fatal("a negative storage price was accepted")
	}

	dir := t.TempDir()
	resolve := func(assignments ...string) (deployPlan, error) {
		return resolveDeployPlan("standard", "a", dir, filepath.Join(dir, "data"), dir, "", "node", "https://node.invalid", "", gatewayDeployArgs{}, assignments)
	}
	plan, err := resolve("storage.price_per_gb_month_sats=250000")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.configContent, "price_per_gb_month_sats = 250000") {
		t.Fatalf("planned config lacks the price:\n%s", plan.configContent)
	}
	if _, err := resolve("storage.price_per_gb_month_sats=-5"); err == nil || !strings.Contains(err.Error(), "price_per_gb_month_sats") {
		t.Fatalf("negative price at deploy: %v", err)
	}
}

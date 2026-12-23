package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
)

const paymentCertificateTestType = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
const paymentCertificateTestCertifier = "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"

func paymentCertificateBase(t *testing.T) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0750); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("[node]\ndata_dir = %q\n[bsv]\nnodes = [\"127.0.0.1:8333\"]\n[certgate]\ncertifiers = [%q]\ntypes = [%q]\n",
		dataDir, paymentCertificateTestCertifier, paymentCertificateTestType)
}

// The key uses the general settings paths: install --set and config set both
// validate it against the paid-route catalog.
func TestCertificatePaymentPathsSettingsSurfaces(t *testing.T) {
	const key, value = "certgate.payments.paths", `["/status", "/tx/{txid}/beef"]`
	base := paymentCertificateBase(t)
	rendered, err := applyDeployAssignments(base, []string{key + "=" + value})
	if err != nil {
		t.Fatalf("install --set: %v", err)
	}
	cfg, err := config.Parse([]byte(rendered))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.CertGate.Payments.Paths, ","); got != "/status,/tx/{txid}/beef" {
		t.Fatalf("install --set loaded %q", got)
	}
	if _, err := applyDeployAssignments(base, []string{key + `=["/mesh/status"]`}); err == nil || !strings.Contains(err.Error(), `"/mesh/status"`) {
		t.Fatalf("install --set accepted a free route: %v", err)
	}

	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte(base), 0640); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
	if _, err := store.SetAssignment(key+`=["/nowhere"]`, settings.OverlayLayer); err == nil {
		t.Fatal("config set accepted a path outside the catalog")
	}
	if _, err := store.SetAssignment(key+"="+value, settings.OverlayLayer); err != nil {
		t.Fatalf("config set: %v", err)
	}
	if err := operationalValueMatches(store, key, value); err != nil {
		t.Fatal(err)
	}
}

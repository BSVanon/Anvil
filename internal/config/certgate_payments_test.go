package config

import (
	"strings"
	"testing"
)

func withPaidRouteCatalog(t *testing.T, inCatalog func(string) bool) {
	t.Helper()
	paidRouteCatalogMu.RLock()
	previous := paidRouteCatalog
	paidRouteCatalogMu.RUnlock()
	RegisterPaidRouteCatalog(inCatalog)
	t.Cleanup(func() { RegisterPaidRouteCatalog(previous) })
}

func certGatePaymentsBody(paths string) string {
	return "[certgate]\ncertifiers = [\"" + testCertifier + "\"]\ntypes = [\"" + testCertificateType + "\"]\n" +
		"[certgate.payments]\npaths = " + paths + "\n"
}

func TestCertGatePaymentsValidPaths(t *testing.T) {
	withPaidRouteCatalog(t, func(path string) bool { return path == "/status" || path == "/broadcast" })
	cfg, err := Parse([]byte(certGatePaymentsBody(`["/status", "/broadcast"]`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.CertGate.Payments.Paths, ","); got != "/status,/broadcast" {
		t.Fatalf("paths = %q", got)
	}
}

func TestCertGatePaymentsEmptyIsOff(t *testing.T) {
	withPaidRouteCatalog(t, nil)
	for _, body := range []string{
		"[node]\nname = \"test\"\n",
		certGatePaymentsBody(`[]`),
	} {
		cfg, err := Parse([]byte(body))
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if len(cfg.CertGate.Payments.Paths) != 0 {
			t.Fatalf("paths became active: %+v", cfg.CertGate.Payments)
		}
	}
}

func TestCertGatePaymentsInvalidPaths(t *testing.T) {
	withPaidRouteCatalog(t, func(path string) bool { return path == "/status" })
	for name, tc := range map[string]struct{ body, want string }{
		"outside catalog": {certGatePaymentsBody(`["/status", "/nowhere"]`), `[certgate.payments] paths: "/nowhere" is not a paid route in the node's catalog`},
		"relative":        {certGatePaymentsBody(`["status"]`), `[certgate.payments] paths: "status" is not a paid route in the node's catalog`},
		"duplicate":       {certGatePaymentsBody(`["/status", "/status"]`), `[certgate.payments] paths lists "/status" more than once`},
		"no certgate":     {"[certgate.payments]\npaths = [\"/status\"]\n", "[certgate.payments] paths requires [certgate] certifiers and types"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// Without a registered catalog nothing can be checked, so a path is refused.
func TestCertGatePaymentsWithoutCatalogFailsClosed(t *testing.T) {
	withPaidRouteCatalog(t, nil)
	if _, err := Parse([]byte(certGatePaymentsBody(`["/status"]`))); err == nil {
		t.Fatal("a path was accepted with no catalog to check it against")
	}
}

// A non-empty paths makes the node certificate-only for BRC-31: the fixed
// warning says so once, and only then.
func TestCertGatePaymentsWarnsCertificateOnly(t *testing.T) {
	withPaidRouteCatalog(t, func(path string) bool { return path == "/status" })
	count := func(cfg *Config) int {
		n := 0
		for _, warning := range cfg.Warnings {
			if warning == CertGatePaymentsWarning {
				n++
			}
		}
		return n
	}
	cfg, err := Parse([]byte(certGatePaymentsBody(`["/status"]`)))
	if err != nil {
		t.Fatal(err)
	}
	if count(cfg) != 1 {
		t.Fatalf("paths set: warnings %q, want the certificate-only line once", cfg.Warnings)
	}
	if !strings.Contains(CertGatePaymentsWarning, "certificate-only for BRC-31") ||
		!strings.Contains(CertGatePaymentsWarning, "408 CERTIFICATE_TIMEOUT") || !strings.Contains(CertGatePaymentsWarning, "api.brc31_certificate_wait") {
		t.Fatalf("warning does not state the fact: %q", CertGatePaymentsWarning)
	}
	for _, body := range []string{"[node]\nname = \"test\"\n", certGatePaymentsBody(`[]`)} {
		cfg, err := Parse([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if count(cfg) != 0 {
			t.Fatalf("paths empty warned: %q", cfg.Warnings)
		}
	}
}

package config

import (
	"fmt"
	"strings"
	"sync"
)

// CertGatePayments lists the node's own paid routes that require a current
// [certgate] admission before any payment step. Off (empty) by default.
type CertGatePayments struct {
	// Paths uses the same path keys as [api] endpoint_prices: a paid-route
	// catalog path, or a concrete path one of its templated paths matches.
	Paths []string `toml:"paths"`
}

// CertGatePaymentsWarning is the one fixed advisory a non-empty
// [certgate.payments] paths adds to the configuration warnings: the
// handshake then requests the certificate set, which makes every BRC-31
// route on the node require it.
const CertGatePaymentsWarning = "certgate.payments: paths is set, so this node is certificate-only for BRC-31: every BRC-31 route requires the [certgate] certificate set at the handshake, and a BRC-31 client without it gets 408 CERTIFICATE_TIMEOUT after api.brc31_certificate_wait; plain HTTP routes are unaffected"

var (
	paidRouteCatalogMu sync.RWMutex
	paidRouteCatalog   func(string) bool
)

// RegisterPaidRouteCatalog installs the check that a [certgate.payments]
// path names a route in the node's paid-route catalog. The API package
// registers it; without it a configured path cannot be checked and is
// refused.
func RegisterPaidRouteCatalog(inCatalog func(path string) bool) {
	paidRouteCatalogMu.Lock()
	paidRouteCatalog = inCatalog
	paidRouteCatalogMu.Unlock()
}

func validateCertGatePayments(c *CertGateConfig) error {
	paths := c.Payments.Paths
	if len(paths) == 0 {
		return nil
	}
	if !c.Enabled() {
		return fmt.Errorf("[certgate.payments] paths requires [certgate] certifiers and types")
	}
	paidRouteCatalogMu.RLock()
	inCatalog := paidRouteCatalog
	paidRouteCatalogMu.RUnlock()
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if _, dup := seen[path]; dup {
			return fmt.Errorf("[certgate.payments] paths lists %q more than once", path)
		}
		seen[path] = struct{}{}
		if !strings.HasPrefix(path, "/") || inCatalog == nil || !inCatalog(path) {
			return fmt.Errorf("[certgate.payments] paths: %q is not a paid route in the node's catalog", path)
		}
	}
	return nil
}

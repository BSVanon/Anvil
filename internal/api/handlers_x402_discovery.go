package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/version"
)

func (s *Server) handleX402Discovery(w http.ResponseWriter, r *http.Request) {
	priceFor := func(path string) int {
		if s.paymentGate != nil {
			return s.paymentGate.priceForPath(path)
		}
		return 0
	}
	gatedEndpoints := []map[string]interface{}{
		{
			"method":      "GET",
			"path":        "/status",
			"price":       priceFor("/status"),
			"description": "Node health, version, and current header height",
		},
		{
			"method":      "GET",
			"path":        "/stats",
			"price":       priceFor("/stats"),
			"description": "Extended node stats: envelope counts, active topics, mesh peers, overlay registrations",
		},
		{
			"method":      "GET",
			"path":        "/headers/tip",
			"price":       priceFor("/headers/tip"),
			"description": "Current BSV header chain tip with block hash",
		},
		{
			"method":      "GET",
			"path":        "/tx/{txid}/beef",
			"price":       priceFor("/tx/{txid}/beef"),
			"description": "SPV verification — returns transaction in BEEF format with merkle proof",
		},
		{
			"method":      "GET",
			"path":        "/data",
			"price":       priceFor("/data"),
			"description": "Query signed data envelopes by topic. Use ?topic=<name>&limit=<n>",
			"note":        "price may vary by topic monetization model",
		},
		{
			"method":      "GET",
			"path":        "/overlay/lookup",
			"price":       priceFor("/overlay/lookup"),
			"description": "Discover other nodes in the mesh via overlay registrations. Use ?topic=anvil:mainnet",
		},
		{
			"method":      "GET",
			"path":        "/mesh/status",
			"price":       0,
			"description": "Live mesh status: connected peers, active topics, data flow counters, uptime",
		},
		{
			"method":      "POST",
			"path":        "/broadcast",
			"price":       priceFor("/broadcast"),
			"description": "Submit a BEEF-validated transaction for ARC forwarding. Requires auth token OR x402 payment (authOrPay).",
			"note":        "POST; request body is binary BEEF. Returns derived status: propagated | queued | rejected | validated-only.",
		},
		{
			"method":      "GET",
			"path":        "/.well-known/anvil",
			"price":       0,
			"description": "Machine-readable manifest of this node's capabilities, payment options, and mesh info",
		},
		{
			"method":      "GET",
			"path":        "/content/{txid}_{vout}",
			"price":       0,
			"description": "Serve on-chain inscription content directly. Decentralized CDN — no GorillaPool dependency.",
		},
	}

	models := []string{"node_merchant"}
	if s.paymentGate != nil {
		if s.paymentGate.allowPassthrough {
			models = append(models, "passthrough")
		}
		if s.paymentGate.allowSplit {
			models = append(models, "split")
		}
	}
	if s.tokenGate != nil {
		models = append(models, "token")
	}

	result := map[string]interface{}{
		"version":         "0.1",
		"network":         "bsv-mainnet",
		"node":            s.nodeName,
		"settlement":      "BSV",
		"non_custodial":   true,
		"endpoints":       gatedEndpoints,
		"payment_models":  models,
		"payment_methods": s.paymentMethods(),
	}
	if s.contact != "" {
		result["contact"] = s.contact
	}
	writeJSON(w, http.StatusOK, result)
}

// handleIdentity serves /.well-known/identity — node's public identity + bond status.
func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	result := map[string]interface{}{
		"node":    s.nodeName,
		"version": version.Version,
	}

	if s.identityPub != "" {
		result["identity_key"] = s.identityPub
	}

	if s.bondChecker != nil && s.bondChecker.Required() {
		result["bond"] = map[string]interface{}{
			"required": true,
			"min_sats": s.bondChecker.MinSats(),
		}
	} else {
		result["bond"] = map[string]interface{}{
			"required": false,
		}
	}

	writeJSON(w, http.StatusOK, result)
}

// handleX402Info serves /.well-known/x402-info — a combined machine-readable
// endpoint for AI agents. Merges identity, x402 discovery, and protocol spec
// into one response. Compatible with Calhooon x402 agent discovery format.
func (s *Server) handleX402Info(w http.ResponseWriter, r *http.Request) {
	// Accept header: return markdown for LLMs, JSON for machines
	accept := r.Header.Get("Accept")
	if accept == "text/markdown" || accept == "text/plain" {
		s.serveX402InfoMarkdown(w)
		return
	}

	priceFor := func(path string) int {
		if s.paymentGate != nil {
			return s.paymentGate.priceForPath(path)
		}
		return 0
	}

	endpoints := []map[string]interface{}{
		{"method": "GET", "path": "/status", "price": priceFor("/status"), "description": "Node health and header height"},
		{"method": "GET", "path": "/stats", "price": priceFor("/stats"), "description": "Extended stats: envelopes, peers, topics"},
		{"method": "GET", "path": "/data", "price": priceFor("/data"), "description": "Query signed data envelopes by topic"},
		{"method": "GET", "path": "/tx/{txid}/beef", "price": priceFor("/tx/{txid}/beef"), "description": "SPV proof in BEEF format"},
		{"method": "GET", "path": "/overlay/lookup", "price": priceFor("/overlay/lookup"), "description": "Discover mesh peers"},
		{"method": "POST", "path": "/broadcast", "price": priceFor("/broadcast"), "description": "Submit a BEEF tx for ARC forwarding (auth token OR x402)"},
	}

	result := map[string]interface{}{
		"version":   "0.1",
		"protocol":  "anvil-x402",
		"network":   "bsv-mainnet",
		"node":      s.nodeName,
		"endpoints": endpoints,
		"payment": map[string]interface{}{
			"settlement":    "BSV",
			"non_custodial": true,
			"methods":       s.paymentMethods(),
			"discovery":     "/.well-known/x402",
		},
		"authentication": map[string]interface{}{
			"method":         "BRC-31 mutual auth via auth.Peer",
			"key_derivation": "BRC-42",
		},
	}

	if s.identityPub != "" {
		result["identity_key"] = s.identityPub
	}

	if s.bondChecker != nil && s.bondChecker.Required() {
		result["bond"] = map[string]interface{}{
			"required": true,
			"min_sats": s.bondChecker.MinSats(),
		}
	}

	writeJSON(w, http.StatusOK, result)
}

// serveX402InfoMarkdown returns the protocol spec as markdown for LLM consumption.
func (s *Server) serveX402InfoMarkdown(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = w.Write([]byte(x402InfoMarkdown()))
}

// handleStorageQuoteStub returns a canonical-shaped error so the
// @bsv/sdk StorageUploader
// treats Anvil as an unavailable storage provider and continues with
// other configured hosts. We're not lying about being a storage host
// — we just return what the StorageUploader interprets as "this host
// doesn't have quotes right now," same shape `{status:"error"}` it
// expects per StorageUploader.ts:152.
//
// CORS headers are added by the `cors` wrapper at the route
// registration so cross-origin callers (wallet.sendbsv.com) get a
// clean preflight + response instead of the 404-without-headers
// failure that hit production 2026-05-26.
//
// Full canonical /quote + /upload implementation (real x402 pricing,
// retention semantics, BRC storage-host protocol) is a separate
// roadmap item.
func (s *Server) handleStorageQuoteStub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK) // canonical shape uses 200 + error in body, not HTTP 4xx
	_, _ = w.Write([]byte(`{"status":"error","message":"anvil-mesh does not implement canonical StorageUploader /quote yet; use POST /data for envelope upload or configure an actual storage host"}`))
}

// handleAnvilManifest serves /.well-known/anvil — a machine-readable manifest
// describing this node's identity, capabilities, and payment options.

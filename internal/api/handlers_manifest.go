package api

import (
	"net/http"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/version"
)

func (s *Server) handleAnvilManifest(w http.ResponseWriter, r *http.Request) {
	tip := s.headerStore.Tip()

	// Build capabilities from live topics. This route carries no auth layer
	// at all (cors only) — PublicTopics (not Topics) so a private topic's
	// name/count never appears in a manifest any crawler can fetch.
	capabilities := []map[string]interface{}{}
	if s.envelopeStore != nil {
		for topic, count := range s.publicTopics() {
			cap := map[string]interface{}{
				"type":      "data-feed",
				"topic":     topic,
				"envelopes": count,
				"access":    "GET /data?topic=" + topic,
			}
			if s.paymentGate != nil && s.paymentGate.priceForPath("/data") > 0 {
				cap["payment"] = "HTTP-402"
			} else {
				cap["payment"] = "free"
			}
			capabilities = append(capabilities, cap)
		}
	}

	// Static capabilities always available
	capabilities = append(capabilities, map[string]interface{}{
		"type":        "spv-verification",
		"description": "Verify any BSV transaction with merkle proof against synced headers",
		"access":      "GET /tx/{txid}/beef",
		"payment":     "free",
	})
	capabilities = append(capabilities, map[string]interface{}{
		"type":        "header-chain",
		"description": "Full BSV header chain synced to tip",
		"height":      tip,
		"access":      "GET /headers/tip",
		"payment":     "free",
	})

	// Operator-declared custom capabilities (e.g. AVOS oracle relay).
	// Pass-through with no schema enforcement so operators can advertise
	// capabilities Anvil itself has no native awareness of.
	capabilities = append(capabilities, s.customCaps...)

	// Mesh info
	meshInfo := map[string]interface{}{
		"gossip":    "websocket",
		"discovery": "overlay-ship",
	}
	if s.gossipMgr != nil {
		meshInfo["peers"] = s.publicationPolicy.PublicPeerView().Count
	}
	if s.overlayDir != nil {
		meshInfo["known_nodes"] = s.publicSHIPCount()
	}

	result := map[string]interface{}{
		"name":         s.nodeName,
		"protocol":     "anvil-mesh",
		"version":      version.Version,
		"network":      chainnet.Active().PaymentNetwork,
		"capabilities": capabilities,
		"services":     s.publicServices(),
		"payment": map[string]interface{}{
			"standard":      "HTTP-402",
			"settlement":    "BSV",
			"non_custodial": true,
			"methods":       s.paymentMethods(),
			"discovery":     "/.well-known/x402",
		},
		"mesh":   meshInfo,
		"source": "https://github.com/BSVanon/Anvil",
	}
	if s.sidecars != nil && s.publicationPolicy.PublicPeerView().PublishTopology {
		if ads := s.sidecars.Advertisements(false); len(ads) != 0 {
			result["sidecars"] = ads
		}
	}
	if s.contact != "" {
		result["contact"] = s.contact
	}
	writeJSON(w, http.StatusOK, result)
}

// authOrPay allows bearer auth, x402 payment, OR a valid signed envelope to
// access a write endpoint. Checked in order:
//  1. Bearer token (X-Anvil-Auth or Authorization header) — free for operator
//  2. x402 payment gate — if configured
//  3. Signed envelope — body is parsed, signature validated; proves key ownership

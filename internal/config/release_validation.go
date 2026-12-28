package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// validateChangedSectionValues rejects explicit values that the release's
// feature sections cannot honor. Zero remains the documented "use the
// default" value where applicable; a negative value is never reinterpreted.
func validateChangedSectionValues(cfg *Config) error {
	for key, value := range map[string]int{
		"gateway.txt_cache_ttl":   cfg.Gateway.TXTCacheTTL,
		"gateway.txt_stale_grace": cfg.Gateway.TXTStaleGrace,
		"gateway.root_max_age":    cfg.Gateway.RootMaxAge,
	} {
		if value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", key, value)
		}
	}
	for key, value := range map[string]int{
		"content.max_tracked_origins":   cfg.Content.MaxTrackedOrigins,
		"content.max_watched_outpoints": cfg.Content.MaxWatchedOutpoints,
		"content.spend_poll_interval":   cfg.Content.SpendPollInterval,
		"content.tip_pending_timeout":   cfg.Content.TipPendingTimeout,
	} {
		if value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", key, value)
		}
	}
	if cfg.Content.TxFolderMaxBytes < 0 {
		return fmt.Errorf("content.tx_folder_max_bytes must not be negative, got %d", cfg.Content.TxFolderMaxBytes)
	}
	if cfg.Content.TxFolderMinFreeBytes < 0 {
		return fmt.Errorf("content.tx_folder_min_free_bytes must not be negative, got %d", cfg.Content.TxFolderMinFreeBytes)
	}
	if cfg.Content.CacheMaxBytes < 0 {
		return fmt.Errorf("content.cache_max_bytes must not be negative, got %d", cfg.Content.CacheMaxBytes)
	}
	if cfg.Wallet.BondSats < 0 {
		return fmt.Errorf("wallet.bond_sats must not be negative, got %d", cfg.Wallet.BondSats)
	}
	if cfg.Bond.MinSats < 0 {
		return fmt.Errorf("bond.min_sats must not be negative, got %d", cfg.Bond.MinSats)
	}
	// x402_mint_burst, x402_mints_per_minute and nonce_pool_size belonged to
	// the removed X402-Proof scheme and do nothing now, whatever value they
	// hold: a negative one must not stop startup. WarnRemovedProofSchemeSettings
	// (proofoff_warnings.go), which the daemon-start path calls once Load
	// succeeds, already warns about any of the three set away from its
	// default, negative included — nothing more is needed for that case.
	pay := cfg.API
	for key, value := range map[string]int{
		"payment_satoshis":                pay.PaymentSatoshis,
		"app_payments.max_app_price_sats": pay.AppPayments.MaxAppPriceSats,
	} {
		if value < 0 {
			return fmt.Errorf("api.%s must not be negative, got %d", key, value)
		}
	}
	for path, price := range cfg.API.EndpointPrices {
		if price < 0 {
			return fmt.Errorf("api.endpoint_prices[%q] must not be negative, got %d", path, price)
		}
	}
	for _, peer := range cfg.Mesh.AllowedPeers {
		if !isCompressedPubKeyHex(peer) {
			return fmt.Errorf("mesh.allowed_peers: %q is not a valid compressed public key in hex", peer)
		}
	}
	for _, peer := range cfg.Overlay.NamedPeers {
		peer = strings.TrimSpace(peer)
		if peer == "" {
			continue
		}
		u, err := url.ParseRequestURI(peer)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("overlay.named_peers: %q is not a valid HTTP(S) base URL", peer)
		}
	}
	if len(cfg.Overlay.PublishTopics) > 0 {
		publicURL, err := url.ParseRequestURI(cfg.Node.PublicURL)
		if err != nil || publicURL.Host == "" || publicURL.Scheme != "https" {
			return fmt.Errorf("overlay.publish_topics requires node.public_url to be a non-empty HTTPS base URL")
		}
		for _, name := range cfg.Overlay.PublishTopics {
			if !declared.IsManagerName(name) && !declared.IsServiceName(name) {
				return fmt.Errorf("overlay.publish_topics: %q is not a valid tm_* or ls_* name: %w", name, declared.InvalidNameError())
			}
			if !publication.AdvertisableName(overlay.ProtocolSHIP, name) && !publication.AdvertisableName(overlay.ProtocolSLAP, name) {
				return fmt.Errorf("overlay.publish_topics: %q is valid for BRC-87 but outside the canonical discovery grammar, so it cannot be advertised", name)
			}
		}
	}
	return nil
}

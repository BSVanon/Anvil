package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

// ContentConfig configures version tracking for /content: the BRC-159
// token chains this node follows from a set of origins, so that
// /content/<origin>?seq= can serve each origin's versions. A node that sets
// no track_origins and does not run [gateway] tracks nothing, and serves
// /content and POST /broadcast exactly as a node without this section.
type ContentConfig struct {
	// IsolatedHost is the parent DNS host for opt-in per-app content
	// origins. Empty (the default) keeps /content on the node origin.
	IsolatedHost string `toml:"isolated_host"`

	// TrackOrigins lists the origin outpoints ("txid_vout" or "txid.vout")
	// this node follows. A gateway also follows the origins its sites file
	// allows. Load normalizes each to "txid_vout" and refuses one that is
	// not an outpoint.
	TrackOrigins []string `toml:"track_origins"`

	// MaxTrackedOrigins caps the tracked set; origins past it are not
	// tracked. 0 or unset: 1000.
	MaxTrackedOrigins int `toml:"max_tracked_origins"`

	// MaxWatchedOutpoints caps the outpoints the spend watch follows at
	// once. 0 or unset: 10000.
	MaxWatchedOutpoints int `toml:"max_watched_outpoints"`

	// SpendPollInterval is how often, in seconds, each watched outpoint is
	// looked up on WhatsOnChain, with ±20% jitter; every lookup shares one
	// limit of 1 request a second. 0 or unset: 600.
	SpendPollInterval int `toml:"spend_poll_interval"`

	// TipPendingTimeout is how long, in seconds, a verified but unmined tip
	// may stay unmined before it, and every link after it, is rolled back.
	// 0 or unset: 86400.
	TipPendingTimeout int `toml:"tip_pending_timeout"`

	// TxFolder is a directory holding one file per transaction, named
	// "<txid>.tx" and holding that transaction's raw (binary, not hex)
	// bytes — written by the operator's own app, read by Anvil before
	// every other raw-transaction source. See internal/txsource and
	// docs/operator/content-sources.md. Empty (the default) means this
	// source is off.
	TxFolder string `toml:"tx_folder"`

	// TxFolderMaxBytes caps the size of a file this node will read from
	// TxFolder; a larger file is refused without being read. 0 or unset:
	// 100000000 (100 MB, the miners' published transaction size limit).
	TxFolderMaxBytes int64 `toml:"tx_folder_max_bytes"`

	// TxFolderMinFreeBytes is the free space required before the node writes a
	// transaction file. 0 or unset is 1 GiB.
	TxFolderMinFreeBytes int64 `toml:"tx_folder_min_free_bytes"`

	// CacheMaxBytes caps the in-memory content cache. 0 disables caching;
	// unset uses 256 MiB.
	CacheMaxBytes    int64 `toml:"cache_max_bytes"`
	cacheMaxBytesSet bool

	// Serve is which on-chain content the API's /content routes answer
	// with: "all" (the default: any), "scoped" (only transactions in
	// TxFolder and the content scope of an allowed origin) or "off" (none).
	// Gateway site hosts keep their own scope in every mode. See
	// content_serve.go and docs/operator/content-serving.md.
	Serve string `toml:"serve"`

	// AllowOrigins lists, for Serve = "scoped", origin outpoints whose
	// content scope is served besides TrackOrigins' (and a gateway's
	// sites'). Load normalizes each as it does TrackOrigins.
	AllowOrigins       []string `toml:"allow_origins"`
	CacheTTL           string   `toml:"cache_ttl"`
	FetchTimeout       string   `toml:"fetch_timeout"`
	TrackInterval      string   `toml:"track_interval"`
	TrackRetryMax      string   `toml:"track_retry_max"`
	CredentialCacheTTL string   `toml:"credential_cache_ttl"`
}

func (c ContentConfig) CacheTTLDuration() time.Duration      { return durationValue(c.CacheTTL) }
func (c ContentConfig) FetchTimeoutDuration() time.Duration  { return durationValue(c.FetchTimeout) }
func (c ContentConfig) TrackIntervalDuration() time.Duration { return durationValue(c.TrackInterval) }
func (c ContentConfig) TrackRetryMaxDuration() time.Duration { return durationValue(c.TrackRetryMax) }
func (c ContentConfig) CredentialCacheTTLDuration() time.Duration {
	return durationValue(c.CredentialCacheTTL)
}

const (
	defaultContentMaxTrackedOrigins         = 1000
	defaultContentMaxWatchedOutpoints       = 10000
	defaultContentSpendPollInterval         = 600   // 10m
	defaultContentTipPendingTimeout         = 86400 // 24h
	defaultTxFolderMaxBytes                 = 100_000_000
	defaultTxFolderMinFreeBytes             = 1_073_741_824
	defaultContentCacheMaxBytes       int64 = 268_435_456
)

// finalizeContent applies [content]'s defaults and checks its origins.
func finalizeContent(cfg *Config) error {
	c := &cfg.Content
	if c.IsolatedHost != "" && !validLowerDNSHostname(c.IsolatedHost) {
		return fmt.Errorf("content.isolated_host must be a lowercase DNS hostname without a scheme, port, or path, got %q", c.IsolatedHost)
	}
	if c.MaxTrackedOrigins <= 0 {
		c.MaxTrackedOrigins = defaultContentMaxTrackedOrigins
	}
	if c.MaxWatchedOutpoints <= 0 {
		c.MaxWatchedOutpoints = defaultContentMaxWatchedOutpoints
	}
	if c.SpendPollInterval <= 0 {
		c.SpendPollInterval = defaultContentSpendPollInterval
	}
	if c.TipPendingTimeout <= 0 {
		c.TipPendingTimeout = defaultContentTipPendingTimeout
	}
	for i, o := range c.TrackOrigins {
		n, ok := normalizeOutpoint(strings.TrimSpace(o))
		if !ok {
			return fmt.Errorf(`invalid [content] track_origins entry %q: want "txid_vout" or "txid.vout"`, o)
		}
		c.TrackOrigins[i] = n
	}
	if err := finalizeContentServe(cfg); err != nil {
		return err
	}
	if c.TxFolderMaxBytes <= 0 {
		c.TxFolderMaxBytes = defaultTxFolderMaxBytes
	}
	if c.TxFolderMinFreeBytes <= 0 {
		c.TxFolderMinFreeBytes = defaultTxFolderMinFreeBytes
	}
	if !c.cacheMaxBytesSet {
		c.CacheMaxBytes = defaultContentCacheMaxBytes
	}
	if c.TxFolder != "" && !filepath.IsAbs(c.TxFolder) {
		return fmt.Errorf("content.tx_folder must be an absolute path, got %q", c.TxFolder)
	}
	return nil
}

func validLowerDNSHostname(host string) bool {
	// The isolated content label may consume the DNS maximum of 63 bytes.
	// Leave room for it and the separating dot within the 253-byte hostname cap.
	return validLowerDNSName(host, 189)
}

func validLowerDNSName(host string, maxLength int) bool {
	if len(host) == 0 || len(host) > maxLength || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func warnContentFolder(cfg *Config) {
	c := &cfg.Content
	if c.TxFolder == "" {
		return
	}
	info, err := os.Stat(c.TxFolder)
	switch {
	case err != nil && os.IsNotExist(err):
		rel, relErr := filepath.Rel(filepath.Clean(cfg.Node.DataDir), filepath.Clean(c.TxFolder))
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return
		}
		cfg.addWarning("content.tx_folder does not exist yet; reads will miss until it is created")
	case err != nil:
		cfg.addWarning(fmt.Sprintf("content.tx_folder cannot be inspected (error_class=%s); reads will miss until it is accessible", errclass.ErrorClass(err)))
	case !info.IsDir():
		cfg.addWarning("content.tx_folder is not a directory; reads will miss until it names a directory")
	}
}

// normalizeOutpoint returns "txid_vout" with a lowercase txid, from either
// of BRC-159's two string forms.
func normalizeOutpoint(s string) (string, bool) {
	i := strings.LastIndexAny(s, "_.")
	if i != 64 {
		return "", false
	}
	for _, c := range s[:i] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return "", false
		}
	}
	vout, err := strconv.ParseUint(s[i+1:], 10, 32)
	if err != nil {
		return "", false
	}
	return strings.ToLower(s[:i]) + "_" + strconv.FormatUint(vout, 10), true
}

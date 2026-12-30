package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/netguard"
)

// Fixed refusal messages. They never carry the offending value, because the
// configured URLs embed monitor tokens.
const opsURLMessage = "must be an https URL; http is accepted only for a loopback host"

const (
	defaultPeerSilenceAfterText = "15m"
	defaultPeerSilenceAfter     = 15 * time.Minute
	minPeerSilenceAfter         = 2 * time.Minute
	maxPeerSilenceAfter         = 24 * time.Hour
)

// ErrWatchPeers is the fixed refusal for a bad ops.watch_peers entry. It
// echoes no entry, so it is safe to show on any operator surface.
var ErrWatchPeers = errclass.Fixed("ops.watch_peers entries must be compressed public keys in hex (66 characters)")

// MaxWatchPeers caps ops.watch_peers. The mesh holds at most a few dozen
// direct peers, and each detach scans the list.
const MaxWatchPeers = 64

// ErrWatchPeersCap is the fixed refusal for a list over MaxWatchPeers.
var ErrWatchPeersCap = errclass.Fixed("ops.watch_peers lists at most 64 peers")

// OpsConfig holds the operator-only [ops] keys. All are off or defaulted.
// The alert URL is a secret: settings output redacts it, and nothing logs it
// or shows it on a public route. The peer-watch keys apply on restart.
type OpsConfig struct {
	AlertWebhookURL string `toml:"alert_webhook_url"`

	// AlertLabel is a private server name carried only in the alert webhook
	// body. It is a name, not a secret, but it is never public: not in the
	// mesh, adverts, heartbeats or any public route (see ops_label.go).
	AlertLabel string `toml:"alert_label"`

	// WatchPeers lists mesh peer identity keys (compressed public keys, hex)
	// whose silence the doctor reports as mesh.peer_silence. Empty is off.
	WatchPeers []string `toml:"watch_peers"`
	// PeerSilenceAfter is how long a watched peer may go without a live mesh
	// connection before it counts as silent. Empty means the 15m default;
	// accepted range 2m to 24h.
	PeerSilenceAfter string `toml:"peer_silence_after"`
	// RootObservation lets root's doctor timer write this node's root
	// observation file, which feeds the root-only doctor rows. Root reads it
	// at each timer run; false makes the next run remove the file. Default true.
	RootObservation bool `toml:"root_observation"`

	WatchSites        []WatchSiteConfig `toml:"watch_sites"`
	WatchDoH          []string          `toml:"watch_doh"`
	WatchInterval     string            `toml:"watch_interval"`
	WatchFilesPerPass int               `toml:"watch_files_per_pass"`
	WatchVersionHold  string            `toml:"watch_version_hold"`
}

// Enabled reports whether the alert webhook is configured.
func (o OpsConfig) Enabled() bool { return o.AlertWebhookURL != "" }

// PeerSilenceAfterDuration returns the validated silence limit.
func (c OpsConfig) PeerSilenceAfterDuration() time.Duration {
	if d := durationValue(c.PeerSilenceAfter); d > 0 {
		return d
	}
	return defaultPeerSilenceAfter
}

// WatchedPeers returns the watch list trimmed, lowercased and without
// duplicates, in the order first given.
func (c OpsConfig) WatchedPeers() []string {
	seen := make(map[string]struct{}, len(c.WatchPeers))
	out := make([]string, 0, len(c.WatchPeers))
	for _, peer := range c.WatchPeers {
		peer = strings.ToLower(strings.TrimSpace(peer))
		if _, dup := seen[peer]; dup {
			continue
		}
		seen[peer] = struct{}{}
		out = append(out, peer)
	}
	return out
}

// finalizeOps validates the [ops] section. finalizeGoodNeighbour is its one
// caller (the [ops] keys sit beside [monitor]; parse.go is at its size cap).
func finalizeOps(o *OpsConfig) error {
	o.AlertWebhookURL = strings.TrimSpace(o.AlertWebhookURL)
	if o.AlertWebhookURL != "" && !validOpsURL(o.AlertWebhookURL) {
		return fmt.Errorf("ops.alert_webhook_url %s", opsURLMessage)
	}
	if len(o.WatchPeers) > MaxWatchPeers {
		return ErrWatchPeersCap
	}
	for _, peer := range o.WatchPeers {
		if !isCompressedPubKeyHex(strings.ToLower(strings.TrimSpace(peer))) {
			return ErrWatchPeers
		}
	}
	if o.PeerSilenceAfter == "" {
		o.PeerSilenceAfter = defaultPeerSilenceAfterText
	}
	if err := validateDuration("ops.peer_silence_after", o.PeerSilenceAfter, minPeerSilenceAfter, maxPeerSilenceAfter); err != nil {
		return err
	}
	return finalizeOpsWatch(o)
}

// validOpsURL accepts an absolute https URL, or an http URL whose host is
// loopback (local testing). It reports nothing about why a value is refused.
func validOpsURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Fragment != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return netguard.IsLoopbackHost(u.Hostname())
	}
	return false
}

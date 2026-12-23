package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// Fixed refusal messages. They never carry the offending value, because the
// configured URLs embed monitor tokens.
const opsURLMessage = "must be an https URL; http is accepted only for a loopback host"

// OpsConfig holds the operator-only alert knob. It is empty (off) by default.
// The URL is a secret: settings output redacts it, and nothing logs it or
// shows it on a public route.
type OpsConfig struct {
	AlertWebhookURL string `toml:"alert_webhook_url"`
}

// Enabled reports whether the alert webhook is configured.
func (o OpsConfig) Enabled() bool { return o.AlertWebhookURL != "" }

func finalizeOps(o *OpsConfig) error {
	o.AlertWebhookURL = strings.TrimSpace(o.AlertWebhookURL)
	if o.AlertWebhookURL != "" && !validOpsURL(o.AlertWebhookURL) {
		return fmt.Errorf("ops.alert_webhook_url %s", opsURLMessage)
	}
	return nil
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

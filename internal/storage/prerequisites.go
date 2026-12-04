package storage

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/config"
)

// ValidatePublicURL requires the public HTTPS base used by UHRP adverts.
func ValidatePublicURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.ParseRequestURI(trimmed)
	if raw != trimmed || err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("storage.enabled requires node.public_url to be a non-empty HTTPS base URL")
	}
	return nil
}

// CheckPublicURL applies the prerequisite only while storage is enabled.
func CheckPublicURL(cfg *config.Config) error {
	if cfg == nil || !cfg.Storage.Enabled {
		return nil
	}
	return ValidatePublicURL(cfg.Node.PublicURL)
}

package config

import (
	"fmt"
	"slices"
	"strings"
)

// IsCatalogPublisherKey reports whether value is a compressed secp256k1 public key in hex.
func IsCatalogPublisherKey(value string) bool {
	return isCompressedPubKeyHex(value) && isOnCurveKey(value)
}

func finalizeCatalogAPI(c *APIConfig) error {
	if c.ExplorerPublisher != "" && !IsCatalogPublisherKey(c.ExplorerPublisher) {
		return fmt.Errorf("api.explorer_publisher: must be a valid compressed public key in hex")
	}
	c.ExplorerPublisher = strings.ToLower(c.ExplorerPublisher)

	names := make([]string, 0, len(c.AppPublishers))
	for i, entry := range c.AppPublishers {
		cut := strings.LastIndexByte(entry, '=')
		if cut <= 0 || !IsCatalogPublisherKey(entry[cut+1:]) {
			return fmt.Errorf("api.app_publishers: %q is not <name>=<valid compressed public key hex>", entry)
		}
		name := entry[:cut]
		if slices.ContainsFunc(names, func(other string) bool { return strings.EqualFold(name, other) }) {
			return fmt.Errorf("api.app_publishers: name %q is listed twice", name)
		}
		names = append(names, name)
		c.AppPublishers[i] = name + "=" + strings.ToLower(entry[cut+1:])
	}

	if origin, ok := normalizeOutpoint(strings.TrimSpace(c.ExplorerOrigin)); ok && slices.Contains(PreviousExplorerOrigins[:], origin) {
		c.ExplorerOrigin = DefaultExplorerOrigin
	}
	return nil
}

// AppPublisherMap returns the app publisher pins validated by finalizeCatalogAPI.
func (c APIConfig) AppPublisherMap() map[string]string {
	pins := make(map[string]string, len(c.AppPublishers))
	for _, entry := range c.AppPublishers {
		cut := strings.LastIndexByte(entry, '=')
		if cut > 0 {
			pins[entry[:cut]] = entry[cut+1:]
		}
	}
	return pins
}

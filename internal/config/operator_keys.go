package config

import (
	"fmt"
	"strings"
)

// normalizeOperatorKeys validates the BRC-31 identities accepted by the
// operator API, lowercases them, and preserves first-seen order while
// removing duplicates.
func normalizeOperatorKeys(api *APIConfig) error {
	seen := make(map[string]struct{}, len(api.OperatorKeys))
	keys := make([]string, 0, len(api.OperatorKeys))
	for _, raw := range api.OperatorKeys {
		key := strings.ToLower(strings.TrimSpace(raw))
		if !isCompressedPubKeyHex(key) {
			return fmt.Errorf("api.operator_keys: %q is not a valid compressed public key in hex", raw)
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	api.OperatorKeys = keys
	return nil
}

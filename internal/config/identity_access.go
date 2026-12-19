package config

import (
	"fmt"
	"strings"
)

// Identity access modes for node services.
const (
	AllowOperator = "operator"
	AllowListed   = "listed"
	AllowOpen     = "open"
)

// finalizeIdentityAccess validates the mode and keeps normalized keys in first-seen order.
func finalizeIdentityAccess(section, defaultMode string, allow *string, identities *[]string) error {
	*allow = strings.ToLower(strings.TrimSpace(*allow))
	if *allow == "" {
		*allow = defaultMode
	}
	switch *allow {
	case AllowOperator, AllowListed, AllowOpen:
	default:
		return fmt.Errorf("%s.allow must be %q, %q or %q, got %q", section, AllowOperator, AllowListed, AllowOpen, *allow)
	}
	seen := make(map[string]struct{}, len(*identities))
	var ids []string
	for _, raw := range *identities {
		id := strings.ToLower(strings.TrimSpace(raw))
		if !isCompressedPubKeyHex(id) {
			return fmt.Errorf("%s.allowed_identities: entry is not a valid compressed public key in hex", section)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	*identities = ids
	return nil
}

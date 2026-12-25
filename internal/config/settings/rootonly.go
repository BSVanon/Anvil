package settings

import (
	"sort"
	"strings"
)

// rootOnlyKeys is the single policy table for settings the unprivileged
// daemon must never write into its data-directory overlay.
var rootOnlyKeys = map[string]struct{}{
	"api.tls_cert":         {},
	"api.tls_key":          {},
	"bsv.network":          {},
	"content.tx_folder":    {},
	"gateway.http_listen":  {},
	"gateway.https_listen": {},
	"gateway.sites_file":   {},
	"identity.wif":         {},
	"node.api_listen":      {},
	"node.data_dir":        {},
	"node.listen":          {},
	"node.mode":            {},
}

// IsRootOnly reports whether key may only be changed in the base file.
func IsRootOnly(key string) bool {
	_, ok := rootOnlyKeys[key]
	return ok
}

func rootOnlyLike(key string) bool {
	// The IP issuance switch selects certificates on an existing listener.
	if key == "gateway.ip_tls" {
		return false
	}
	leaf := key[strings.LastIndex(key, ".")+1:]
	return strings.HasSuffix(leaf, "_dir") ||
		strings.HasSuffix(leaf, "_file") ||
		strings.HasSuffix(leaf, "_path") ||
		leaf == "tx_folder" || leaf == "sites_file" ||
		strings.Contains(leaf, "listen") || strings.Contains(leaf, "tls") ||
		key == "node.mode" || strings.HasPrefix(key, "identity.")
}

// HostLocalKeys lists the settings that describe one server's own layout: the
// data directory, listen addresses, TLS file paths, the sites file and the
// transaction folder. They are the root-only keys less the identity key and
// the node mode, which an identity import carries on purpose.
func HostLocalKeys() []string {
	keys := make([]string, 0, len(rootOnlyKeys))
	for key := range rootOnlyKeys {
		if key != "identity.wif" && key != "node.mode" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

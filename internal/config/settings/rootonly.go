package settings

import "strings"

// rootOnlyKeys is the single policy table for settings the unprivileged
// daemon must never write into its data-directory overlay.
var rootOnlyKeys = map[string]struct{}{
	"api.tls_cert":         {},
	"api.tls_key":          {},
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

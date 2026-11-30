package gateway

import "path/filepath"

const operatorSitesFileName = "gateway-operator-sites.conf"

// OperatorSitesFile is the unprivileged daemon's hot-reloaded site overlay.
func OperatorSitesFile(dataDir string) string {
	return filepath.Join(dataDir, operatorSitesFileName)
}
